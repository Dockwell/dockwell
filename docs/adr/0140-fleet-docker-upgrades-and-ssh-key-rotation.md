# 0140. Fleet Docker upgrades and SSH key rotation

- Status: Proposed
- Date: 2026-12-16

## Context

The PRD's Fleet row "Fleet actions across a tag selector in canary waves: OS patches, Docker and agent upgrades, SSH key rotation" (P1) is built in part. [ADR 0094](0094-fleet-actions.md) gave OS updates, system service actions, reboots and agent upgrades a set of servers, waves, a pause and stop on failure. A dedicated Docker upgrade and fleet SSH key rotation are missing. The mock `Fleet-Action.dc.html` draws both as action cards: "Upgrade Docker, restarts containers on each server" and "Rotate SSH keys".

What exists already:

- **Docker's packages can be installed today as OS updates** ([ADR 0043](0043-package-updates-on-a-server.md), [ADR 0064](0064-a-change-on-a-server-installing-updates-and-rebooting.md)). `internal/agent/updates` marks `docker-ce`, `docker.io`, `docker-engine`, `moby-engine`, `containerd.io`, `containerd` and `runc` as restarting Docker. The plan lists each service that stops, and says containers keep running only when live-restore is on and the engine stays on its `major.minor` (`samePatchLine`). After the restart, the step waits up to 2 minutes for each service to be healthy, and lists what stayed down. It starts nothing itself. The install offers whatever the package manager has. It can't pick a version, and the plan has no waves rule for replicas.
- **Docker settings** ([ADR 0107](0107-docker-inventory-and-changes-on-a-server.md)) read `live-restore` and don't change it. The daemon editor refuses a restart on a Swarm node. `internal/docker` reads `SecurityOptions` (`Rootless()`) and requires API 1.41 (Docker 20.10) at least.
- **The scheduler** ([ADR 0118](0118-a-small-scheduler-replicas-pools-cordon-and-drain.md)) places one replica per server, by pool labels. It can cordon and drain a server, and a reboot can drain first (`PlanRebootRequest.drain`) to servers the change doesn't reboot.
- **Fleet ingress** ([ADR 0120](0120-fleet-ingress.md), [ADR 0129](0129-fleet-upstream-identity-and-live-upstreams.md)):
  - It takes a replica out of every ingress's list before a step replaces it (`Engine.SetReplicaDrain`, up to `DrainFor`, 30 s).
  - It checks that a server serves each fleet domain with an HTTPS request from the control plane to the server's public address, as a visitor's would be.
- **Builders** hold their server against anything that restarts Docker ([ADR 0122](0122-fleet-builders-and-image-distribution.md)).
- **Database failover** ([ADR 0137](0137-automatic-database-failover.md)):
  - It pauses while a `Reboot`, `InstallUpdates` or `AgentUpgrade` step applies on the primary's server.
  - A connected **Promote replica** switches over with no data loss, and a failback seeds a fresh volume ([ADR 0119](0119-postgresql-read-replicas.md), [ADR 0123](0123-sql-and-key-value-read-replicas.md)).
  - A failover-armed primary starts only after its lease check (`GuardStart`).
- **SSH keys** ([ADR 0052](0052-a-servers-firewall-ssh-and-fail2ban.md)):
  - `ListServerSshKeys` and `EditServerSshKey` add or remove one public key for one account on one server, with a passkey, in the standard `~/.ssh/authorized_keys` only.
  - Removal is refused unless another unrestricted key stays and the account can still sign in with a password.
  - The edit is a direct call with an audit event (`ssh.key_add`, `ssh.key_remove`), not a change with a plan.
  - The SSH settings trial proves a fresh login with a one-time command and a journal entry that names the key (`internal/agent/ssh_proof.go`).
- **Passkeys for changes:** a change that is as good as root asks for `STEP_UP_ACTION_APPLY_ROOT_CHANGE`, whose proof binds the change's ID, not its plan's fingerprint.

The agent never uses SSH. The SSH keys here belong to the people and tools that sign in to the servers.

## Decision

### 1. Two new fleet actions, each a change over a set

- **`PlanDockerUpgrade` and `PlanSshKeyRotation`** join `ChangeService`. Like the actions in ADR 0094, each takes `server_ids` or a `selector` and a `FleetRollout`. Each is an edit of every server's host that makes no revision, with a plan per server, waves, a fingerprint and Activity. One server is a set of one.
- **A server that's offline at planning isn't in the change,** and the plan names it in a note, as ADR 0094 does.

### 2. Docker: what is upgraded, and from where

- **apt first.** The first slices upgrade Docker on Debian and Ubuntu with apt only.
  - dnf (AlmaLinux, Rocky, Fedora, RHEL) comes in a later slice. It brings its own simulation, version pinning, transaction handling, recovery and tests.
  - apk (Alpine) is refused, as Alpine ships one Docker per release.
  - Until its slice lands, a dnf server is left out with a note.
- **The agent reports how Docker was installed** (`DockerInstall`, on `DockerServerSummary` and in the plan):
  - **Docker's repository:** `dockerd` belongs to `docker-ce`, from an apt repository that carries more than one `docker-ce` version. The plan names that repository's host, `download.docker.com` or a mirror.
  - **The distribution's package:** `docker.io` follows the distribution's own release. The action offers only the newest version the distribution has, with no choice of version.
  - **Refused, each with why and the fix:**
    - a static install, where `dockerd` belongs to no package;
    - a snap (`dockerd` under `/snap`), which snapd refreshes on its own schedule;
    - Podman answering on Docker's socket (`Components` names Podman);
    - a rootless engine (`name=rootless`);
    - Docker Desktop;
    - a Swarm node, where Dockwell can't tell what a restart stops, as ADR 0107 says;
    - anything else the agent can't place.

    For example: "Docker on web-3 was installed from a static archive, not a package, so Dockwell can't upgrade it. Install Docker from Docker's repository on web-3, then plan again."
  - **Moving a server from `docker.io` to Docker's repository** removes and replaces packages. It's refused in this action and left for later.
- **Version choice:**
  - **The default is the newest release within each server's current major,** so 27.3.1 goes to the newest 27.x that its repository has.
  - **A newer major only by choice:** "Newest 28.x", or one exact version from the list the agent reads (`apt-cache madison`). The panel offers the versions that every server in the set has. With an exact version, a server whose repository lacks it isn't in the change, and a note says so.
  - **Never a version the agent doesn't support.** The agent build carries the newest Docker major that CI's real-Docker job tests (`docker.NewestTested`). A newer major is listed, greyed, with "Dockwell 0.x hasn't been tested with Docker 30 yet". Below API 1.41 is refused, as today.
  - **Never a downgrade** (section 4).
- **Storage stays as it is.** An upgrade that would change the storage driver or the image store's snapshotter is refused. The agent build lists the version moves known to change either one (`docker.StorageMoves`), and the step checks `Driver` and the `driver-type` after the restart. If either changed anyway, the step fails and the server stays held (section 4).
- **What moves together:** `docker-ce` and `docker-ce-cli` go to the version chosen. `containerd.io` and whichever of `docker-buildx-plugin`, `docker-compose-plugin` and `docker-ce-rootless-extras` are already installed go to the newest version in the repository.
- **Nothing unexpected:** nothing new is installed, and nothing is removed (`--no-remove`). A simulation that would add, remove or upgrade any package outside that set is refused, naming the packages.
- **The plan is the simulation,** as in ADR 0064. The agent simulates the exact command with `name=version` pins, and the plan lists each package from one version to the next. The step simulates again as it starts, and refuses if anything differs.
- **Each server's row says the change and what stops:** "web-1: Docker 27.3.1 to 27.5.1 · 7 Dockwell services and 2 other containers stop for about 40 s". The time comes from the last Docker restart measured on that server, and is left out before one has been measured. The fleet summary reads "12 servers to 27.5.1, 3 already run it, 1 can't (static install)".

### 3. Downtime

- **The plan lists everything the restart touches, per server.** The agent reads it at planning time and again as the step starts. A difference that changes what stops refuses the step, to plan again.
  - Each Dockwell service on the server, and whether it's running, paused or stopped.
  - Each container Dockwell doesn't manage, with its restart policy and whether Docker will start it again. One with `no`, or `on-failure` that ended cleanly, stays down.
  - The members of each Compose project, by project.
  - Volumes whose driver isn't `local`. A plugin-backed volume the agent can't verify is refused: it may not mount again after the restart.
  - The build cache, which survives a restart. Builds running on the server are held, as ADR 0122 holds them.
- **Live-restore isn't changed by this action.** It's read-only in Docker settings (ADR 0107). Turning it on needs a restart of its own, and Docker keeps containers running only across patch releases.
  - The plan says containers keep running only when all of these hold: live-restore is on, the upgrade stays on the same `major.minor`, and the transaction upgrades neither containerd nor runc. The plan says so in those words.
  - After the restart, the step checks that each container's `StartedAt` hasn't changed.
  - Otherwise every container on the server stops, and the plan says so.
- **What comes back after the restart:**
  - Before the install, the agent records which Dockwell services are running and which are paused. The record goes into the step's receipt (section 4).
  - After the restart, the agent brings back each Dockwell service that was running, and pauses again the ones that were paused. It goes by that record, not by reading Docker's stops afterwards, which can't tell a restart's stop from a person's.
  - Database services start only after their lease check (`GuardStart`, ADR 0137).
  - Containers Dockwell doesn't manage are left to Docker. Any that stay down are listed on the step, and Dockwell doesn't start them.
- **Per service on the server, when containers stop:**
  - **A replicated service stays where it is.** Its replica on this server leaves every ingress's list first (`SetReplicaDrain`, as a rollout does), and comes back once it's healthy.
    - The drain fails closed: if connections to the replica remain past the bound, the step fails, as ADR 0129's drain does, and nothing is restarted.
    - The plan names each such service: "api keeps serving from web-2 and web-3". That claim rests on the gate in section 5.
  - **Moving replicas off first** (`drain`, off by default) comes in slice 2, as `PlanRebootRequest.drain` does: the scheduler moves replicas it placed to servers outside the change, before the first wave. It's offered only when such servers can take them. By default nothing moves, because a fleet-wide upgrade leaves no server outside the change, and moving twice costs two rollouts for a restart of under a minute.
  - **A service with one instance has its downtime stated:** "files stops while Docker restarts on web-1". The person applying accepts it.
  - **A database primary stops for the restart and comes back,** after its lease check.
    - Writes stop meanwhile, and the plan says so.
    - The step is added to ADR 0137's list of steps that pause automatic failover (`Reboot`, `InstallUpdates`, `AgentUpgrade`, and now `DockerUpgrade`), with its grace period.
    - Beside each primary with a replica, the plan offers **Promote replica**, which opens that database's own switchover plan. The upgrade never promotes by itself, because a failback costs a full seed.
    - A primary and its standby are never in the same wave (section 5). On the standby's turn, the plan says that the primary's writes wait.
  - **Caddy on the server stops with Docker.** Every connection established through this server's ingress drops, WebSockets and uploads included, and the plan says so. A fleet domain served by other ingress servers keeps serving (the gate in section 5). A domain served from this server alone is named, with its downtime.
- **The server is held** while its step runs, as an install that restarts Docker is held: no other change runs steps on it, and builds wait (ADR 0122).

### 4. Running the upgrade, health and no automatic downgrade

- **Before dispatch,** the control plane records the step as started. The agent then writes a receipt in its data folder: the change, the step, the packages and their versions before and after, and the snapshot of what ran (section 3). Only then does the install begin. A control plane or agent that restarts mid-step reads the receipt and resumes; it never runs the install twice.
- **Local recovery is the agent's.** The agent runs the install outside its own service, as an agent upgrade does (`systemd-run --collect`). It waits for the engine, brings back what ran, and writes the result into the receipt. None of this needs the control plane.
- **Health is the control plane's,** read once the agent reports. Healthy after means all of these:
  1. the engine answers `/_ping`, and `/version` says the version asked, within 2 minutes of the install ending;
  2. the storage driver and snapshotter are as they were;
  3. the agent's Docker client has reconnected and sent a fresh inventory;
  4. each Dockwell service that ran before is running, and healthy by `HealthService`; each that was paused or stopped is still paused or stopped;
  5. each route the server's ingress serves passes fleet ingress's serving check, and each replica taken out of the ingress lists is back in them.

  Services and routes have 5 minutes after the engine is up. What fails is named on the step, with a link to each.
- **The hold outlasts the clock.** The step's limit is 15 minutes, as `RebootLimit`. But the server stays held while its package transaction is still active, past 15 minutes if it must, as the agent's receipt says. A timeout fails the step, and never starts another install there or the next wave.
- **A failure stops the change** with `keep_going` off, as in ADR 0094. With it on, the change goes on (after the gate in section 5) and ends failed, naming each server that failed.
- **No automatic downgrade.** Docker doesn't promise that an engine can go back over the data a newer one has touched.
  - **When the engine doesn't come back,** the step fails, and the server stays held until a person acts. The step says what happened, with the engine's last log lines, and the exact command the agent would run to go back:

    `apt-get install --allow-downgrades docker-ce=5:27.3.1-1~debian.12~bookworm docker-ce-cli=5:27.3.1-1~debian.12~bookworm containerd.io=1.7.22-1`

    It also offers **Release hold** for once the person has fixed it.
  - **When only the apps' health fails,** the newer engine stays. A downgrade would restart everything again, for what is often the app's own fault.
  - **A manual Go back may come in a later slice,** only for version pairs the project has tested as compatible. It would also need the storage driver and snapshotter verified unchanged, every package for the earlier version cached, and a recent backup of the affected volumes. Anything else says it can't go back.

### 5. Waves and availability

- **Canary, batch size, pause and stop on failure are as in ADR 0094.** The wave builder then keeps apart what must not go down together, as a deterministic greedy partition:
  1. Servers are taken in the rollout's order: the canary, then by name.
  2. Each server joins the earliest wave after the canary that has room under the batch size and holds nothing it conflicts with. A server that fits nowhere starts a new wave.
  3. Every wave has at least one server, so there are never more waves than servers.
- **Two servers conflict when they share:**
  - a replica of the same service (ADR 0118);
  - a database's primary and its replica, either way;
  - the ingress servers of a fleet domain;
  - a pool (`pool:` label), counted against `FleetRollout.per_pool`. That's a positive number, 1 by default, and is checked from slice 2.
- **The plan freezes the rules.**
  - The plan holds its waves and what each server was held back for ("web-2 waits for web-1: both run api"), and the fingerprint covers both.
  - The rules carry a version (`Plan.wave_rules`). A plan made under older rules is refused at apply, to plan again, rather than regrouped.
  - A change that resumes keeps the waves it stored and its fingerprint, as ADR 0094's resume does.
  - Topology is checked again at apply and before each wave. If a conflict the plan didn't hold now exists, as after a scale or a new replica, the change waits for a person and says what changed.
- **An availability gate runs before each server's step,** whatever `keep_going` says:
  - every service with a replica on this server has a healthy replica on another server right now;
  - every fleet domain this server serves has another ingress server that passes fleet ingress's serving check (ADR 0120), an HTTPS request from the control plane as a visitor's would be.

  When either fails, the step doesn't start. The change waits for a person, and the step says what failed, with **Check again** and **Stop**. Nothing is restarted on a guess.
- **The same rules and the gate apply to every fleet step that stops a server's containers:** a Docker upgrade, an install whose plan restarts Docker without keeping containers running, and a reboot. A rule is about what stops, not which action stops it. This holds only for plans made after the slice lands. A plan made before keeps the waves it was reviewed with.
- **A set whose rules leave one server per wave** says so on the rollout row, with how many waves that makes.

### 6. The control server

- **It goes last, in a wave of its own,** as ADR 0094 already orders it, and is never the canary.
- **A store in a container there is refused.** When the control plane's store is PostgreSQL in a container on the control server, restarting Docker stops the store under the change that's recording the upgrade.

  "The control plane's store runs in Docker on cp-1, so upgrading Docker there would stop the store mid-change. Upgrade Docker on cp-1 by hand in a maintenance window, or move the store off Docker."

  SQLite, or PostgreSQL that doesn't run in this server's Docker, is fine.
- **What happens meanwhile, where it's allowed:**
  - The control plane is a service on the host, not a container, so it keeps running.
  - The agents keep their streams, as they connect to its own listener.
  - What reaches it through Caddy, including the panel's domain, drops for the restart and comes back. The plan says so.
  - The started step and the agent's receipt are recorded before dispatch (section 4), so the upgrade can't be lost between the two.
- **The upgrade runs on the control server only when every other server in the change has passed.** With `keep_going` on and an earlier failure, the control server isn't upgraded, and the change says why.

### 7. SSH key rotation: whose keys and how

- **What it changes:** the `authorized_keys` of one named login account, such as `deploy`, on each server of the set. The account picker lists the accounts the servers have, each with "on 12 of 14 servers". A server without the account isn't in the change.
- **Three modes, and what each does where the old key is missing:**
  - **Replace a key** (the default) adds a new key, proves it on each server, then removes the old one. A server that doesn't have the old key is left out with a note. **Also add it where the old key isn't** is a choice in the plan, off by default, as that grants access the old key didn't.
  - **Add a key** adds a new key and removes nothing.
  - **Remove a key** removes a key, and names another one that stays and is proven on each server. A server that doesn't have the key has nothing to do and isn't in the change.
- **Where the new key comes from:** pasted, or chosen as a `.pub` file. It's never a private key, as `EditServerSshKey` checks now. Ed25519, ECDSA, the FIDO `sk-` types and RSA of 2048 bits or more are taken. DSA and shorter RSA keys are refused, with why.
- **Dockwell doesn't generate key pairs.** A private half made by the control server or the browser is a secret Dockwell would hand out and couldn't account for afterwards. It would also lead people away from keys kept in an SSH agent or on a hardware token, which can't be exported at all. The CLI runs on the person's machine and uses their own `ssh-keygen` when they ask it to (`--new`), so the private half never leaves that machine.
- **Every server that loses a key needs a fresh login, on that server, with the key that stays.** A `PK_OK` answer only shows that sshd would try a key. It can't show that authentication succeeds: `AuthenticationMethods`, PAM's account checks, a key's own `from=` or `command=`, `AllowUsers` and `DenyUsers`, `MaxAuthTries` and a `Match` per listener all come later. So:
  - **The proof is the SSH settings trial's (ADR 0052),** tied to this operation. For each server, the plan has a one-time challenge for the account. The server's step passes its proof when the agent sees two things:
    - a fresh session of the account running that challenge;
    - a journal or auth-log line naming a public-key login with the kept key's fingerprint, at the session's start.

    The kept key is the new key when replacing, and the key that stays when removing. The session may come from anywhere, as whoever holds the key proves it.
  - **The CLI does this itself,** server by server as the waves go, with the holder's SSH agent or key file (`--prove`, on by default when it has the key). It offers only the kept key (`IdentitiesOnly`), so several identities can't use up `MaxAuthTries`.
  - **The panel** shows each waiting server's command with **Copy**, and counts what's proven: "4 of 12 proven".
  - **The kept key's line must be unrestricted:** no `from=`, `command=`, `restrict`, `no-pty` or a passed `expiry-time`.
  - **sshd must let the key sign in alone.** `sshd -T -C user=<account>,addr=<the proof's address>` must allow public-key login alone (`PubkeyAuthentication yes`, and `AuthenticationMethods` `any` or with `publickey` as a whole method), and must let the account in (`AllowUsers`, `DenyUsers`, `AllowGroups`, `DenyGroups`). Otherwise removal is refused on that server, and Add is all it can take.
  - **Without trustworthy evidence,** where no readable log names the fingerprint of a public-key login, the server can only take **Add**.
  - **`PK_OK` is a cheap pre-check.** After adding the key, the agent asks the running sshd, without a signature, whether it would accept the key. A "no" takes the added key off and fails the step before anyone is asked to sign in. A "yes" proves nothing.
- **The old key goes last.** It's removed only after that server's proof. Just before removal, the agent checks the kept key again: it's still in the file, on the same line, unrestricted, and sshd's effective settings still allow it. An account's last unrestricted key is never removed (the existing rule).
- **Never locking out the person doing it:** removing a key closes no session. The plan names each open session that signed in with the old key: "You're signed in to web-1 with this key. The session stays open." Where the log can't tell which key a session used, the plan says "Key unknown" for that session rather than leaving it out. A person who rotates their own key proves the new one on each server before anything is removed there.
- **The canary can't be turned off** for Replace and Remove. The API refuses `no_canary` for them, as the canary is where a wrong key is found first.

### 8. SSH receipts, recovery and refusals

- **A receipt for each account on each server.**
  - The agent keeps one per account in its data folder, and the change keeps the same facts with its step. The receipt holds:
    - the change and the step;
    - the SHA-256 of `authorized_keys` before the operation;
    - the exact lines it added;
    - the exact lines it is to remove, with their options and comments;
    - the challenge, and the time the added key expires (below).
  - The exact original lines are kept sealed with the change's step, as sealed values are, and only for undo.
- **One operation at a time per account.** A rotation holds the account's keys, under the lock SSH key edits take now (`HoldSSHKeys`), against SSH settings edits and every other key edit for that account, until its step ends.
- **Exact preconditions.** Each write checks that the file's hash is the one the receipt expects: the hash before, or the hash its own last write left. If anything else changed the file, the step stops without writing, and says what changed.
- **Idempotent resume.** A step that runs again after a restart reads the receipt. It adds the line only if it's absent, removes the old line only if it's present and unchanged, and does nothing twice.
- **Only its own lines come back off.** Where the operation backs out, it removes only the lines it added, matched exactly. Backing out happens on a failed pre-check, a person's **Skip** for one server, **Stop**, or expiry.
- **Expiry.** An added key that hasn't been proven within 24 hours is removed by the agent on its own, with or without the control plane. Only that line goes, nothing else, and the step fails, saying so.
- **Undo is a fresh reviewed change.** It restores the exact original lines, options included, from the sealed copy, and takes off the lines the rotation added. It refuses if the file changed since the rotation left it, as its hash says. It takes the same passkey as the rotation.
- **Refusals.** Each names the server, the fact and the fix. In a fleet, the server is left out with a note, and the change is refused only if no server is left.
  - **Root login policy:**
    - `root` where `PermitRootLogin no` is refused, as its keys sign nobody in.
    - `forced-commands-only` is refused, as a proof can't run.
    - `prohibit-password` is fine.
  - **Keys kept by something else:**
    - `AuthorizedKeysCommand`, an `AuthorizedKeysFile` other than `~/.ssh/authorized_keys` (the existing check), or `TrustedUserCAKeys` and `AuthorizedPrincipalsFile` for the account. Dockwell can't tell which keys count there.
    - A `Match` block that sets `AuthorizedKeysFile`, `AuthenticationMethods` or `PubkeyAuthentication` for the account (the existing `checkKeyRemoval` rule).
    - A file that's a symlink, is immutable (`chattr +i`), isn't owned by the account, or carries a configuration manager's header (Ansible, Puppet, Chef, Salt): "deploy's authorized_keys on web-4 is managed by Ansible, so Ansible would undo this change. Rotate the key in Ansible instead."
    - cloud-init isn't refused, as it writes keys once per instance. Where its user data holds the old key, the plan notes that a server made again from that image gets the old key back.
  - **Where a proof can't run:** a server with no readable log of public-key logins, or one whose effective settings don't let the kept key sign in alone, can only take Add (section 7).
- **One server, one way.** Slice 3 moves the server page's SSH card onto this change, as a set of one, and removes `EditServerSshKey`'s direct write. That keeps every key edit a change with a plan, with no exception to the PRD.
  - **Add** is the Add mode.
  - **Remove** is the Remove mode, with a proven key that stays. The existing password rule stays as an alternative for a single server: a removal there may rest on the account's password sign-in instead of a proof, as today.

### 9. Permissions, audit and surfaces

- **Permissions,** the same for both actions and for their undo:
  - an install admin or the owner, in a signed-in session, and never an API token;
  - a passkey whose proof binds the plan's fingerprint. `STEP_UP_ACTION_APPLY_ROOT_CHANGE` binds only the change's ID today. For these two actions, the proof binds the fingerprint, so a plan that changed after review can't be applied with it. That makes them the first root changes to bind it;
  - a Docker upgrade also keeps the typed confirmation that ADR 0064 asks for any install that restarts Docker.
- **Audit and Activity:**
  - Each action is a change on Activity, with its waves and each server's step, and each proof with its address.
  - SSH key rotation also writes the existing `ssh.key_add` and `ssh.key_remove` events for each server, with the account and fingerprints and a link to the change.
  - Summaries are new `ChangeSummaryKind`s, in English and zh-CN: "Upgrade Docker on pool:web to 27.5.1" and "Replace a key for deploy on 14 servers".
- **CLI,** generated from the API and named as the other fleet actions are:
  - `dockwell servers upgrade-docker --selector pool:web [--version 27.5.1 | --major 28] [--drain] [--per-pool 2]`
  - `dockwell servers rotate-ssh-key --account deploy --replace SHA256:… --key ~/.ssh/id_ed25519.pub [--new] [--prove]`
  - each with the rollout flags (`--batch`, `--pause`, `--no-canary`, `--keep-going`), with `--no-canary` refused for Replace and Remove.
- **Panel, the fleet action page:**
  - **Upgrade Docker:**
    - The card's line says what it would do to this set: "12 to 27.5.1, 3 already there, 1 can't".
    - A version picker defaults to "Newest in each server's major", and lists the majors and exact versions every server has, with untested ones greyed and why.
    - The plan's inventory folds per server: Dockwell services, other containers, Compose projects and volumes.
    - **Move replicas first** is off by default and shown only when it can do something.
    - Servers per pool per wave defaults to 1.
  - **Rotate an SSH key:**
    - The card's line is "Replace, add or remove a key for one account".
    - The account picker defaults to the account most servers share, other than root.
    - A segmented mode control: Replace, Add, Remove.
    - The old key picker lists keys by comment and fingerprint with how many servers have each. Remove also has a picker for the key that stays.
    - The new key field takes a paste or a `.pub` file and shows its type and fingerprint as it's checked.
    - Each server that can only take Add says why, in one line.
  - **Field text:** one line of help per field at most, and refusals as a title and one sentence with their action.
  - **The running view** is ADR 0094's. A rotation's servers that wait for proof show a callout: "Sign in with the new key", with each server's command, **Copy**, and the count proven. A step held by the gate in section 5 shows what failed, with **Check again**.
- **Docs:** `docs/fleet.md` gains a section for each action as its slice lands.

### 10. Numbers, migration and capabilities

- **Proto block 760 to 769.** The highest used block on shared messages is 750 to 755 (ADR 0139). ADR 0138 holds 740 to 749. Nothing on main uses 760 to 899. New messages number from 1.
  - `change.proto`:
    - `PlannedResource.docker_upgrade` 760 (`HostDockerUpgrade`: install kind, repository, from, to, packages as `PackageInstall`, the inventory of what stops, whether containers keep running, and the restart time last measured);
    - `PlannedResource.ssh_keys` 761 (`HostSshKeys`: account, mode, added, removed and kept keys as `SshKey`, whether the server can take only Add and why, and open sessions with their key or "unknown");
    - `PlanStep.docker_upgrade` 760 and `PlanStep.ssh_keys` 761;
    - `RolloutWave.held` 762, a server held back to a later wave and why;
    - `FleetRollout.per_pool` 763;
    - `Plan.wave_rules` 765, the version of the wave rules;
    - `ChangeSummaryKind` 760 and 761.
  - New RPCs `PlanDockerUpgrade` and `PlanSshKeyRotation`, with request messages numbered from 1.
  - `docker.proto`: `DockerServerSummary.install` 760 (`DockerInstall`).
  - `agent.proto`:
    - `Hello.docker_upgrades` 760 and `Hello.ssh_key_rotation` 761, the capabilities;
    - `DesiredResource.upgrade_docker` 762 (`UpgradeDocker`: the change, the pinned packages, the expected package set) and `DesiredResource.ssh_keys` 763 (`SshKeyRotation`: the account, the line to add, the lines to remove, the file's hash before, the challenge, the expiry);
    - the proof's progress as a stream message at 764.
  - An agent without the capability isn't in the change, and a note says to upgrade its agent (with **Upgrade agent**).
- **No migration.** Restart times come from earlier steps, as a reboot's time does. The receipts and the sealed original lines live with the change's step. A slice that finds it needs a table takes the next number after main's, 0087 today.
- **The agent build** gains the upgrade unit, the version reader, the receipts and the SSH pre-check, which uses `golang.org/x/crypto/ssh`, already linked for the key parser. Nothing new is listed in `cmd/dockwell/build_test.go`. `make budgets` checks the agent's idle memory with each slice.

### 11. Slices

Each slice ships alone and leaves nothing half done.

1. **Slice 1: Docker upgrade with apt, the inventory, and the availability gates.**
   - What it does:
     - install detection and refusals;
     - the version list and choice, with storage moves refused;
     - the simulation, with unexpected packages refused;
     - the inventory of what stops;
     - receipts before dispatch, and the agent's own unit that brings back what ran;
     - the health checks, the hold that outlasts the clock, and failure with the command to go back, never an automatic downgrade;
     - ingress drain that fails closed;
     - the availability gate before each server;
     - the wave rules for replicas, database pairs and fleet domains, with `Plan.wave_rules`;
     - ADR 0137's failover pause and lease check;
     - the control server last, refused with a containerized store;
     - the fingerprint-bound passkey;
     - the CLI, the panel card and the plan rows.
   - Proto: `PlannedResource` and `PlanStep` 760, `RolloutWave.held` 762, `Plan.wave_rules` 765, `ChangeSummaryKind` 760, `DockerServerSummary.install` 760, agent `Hello.docker_upgrades` 760 and `DesiredResource.upgrade_docker` 762.
   - Packages:
     - `internal/agent/updates` (versions, the simulation for apt, the package-set check);
     - `internal/agent` (the unit, the receipt, the snapshot and bringing back, health facts);
     - `internal/docker` (install kind, `NewestTested`, `StorageMoves`);
     - `internal/revision` (the host step, the wave builder and its version, the gate, the drain, the failover pause);
     - `internal/control/changes` (`PlanDockerUpgrade`), `internal/control/auth` (the fingerprint-bound proof), panel, CLI.
   - Tests:
     - Unit tests on recorded `apt-cache madison` and `apt-cache policy` output from Debian 12 and Ubuntu 24.04.
     - Each refusal: a storage move, an unexpected package, a plugin volume, a containerized store on the control server.
     - The wave builder's partition, its determinism and its bounds, and a stale `wave_rules` refused.
     - The gate holding a step while a service's other replica is unhealthy, and while a domain's other ingress fails its check.
     - A drain with open connections failing closed.
     - Resume from the receipt after a control plane restart, and after an agent restart, mid-upgrade.
     - The hold kept past 15 minutes while the transaction is active.
     - On real Docker, in CI's Docker job: a privileged Debian 12 container that runs systemd as PID 1, with a writable cgroup v2 hierarchy and journald, and Docker's repository served locally from a fixture. `scripts/docker-upgrade-fixture.sh <dir>` fetches the fixture once, as `scripts/ingress-tools.sh` fetches Caddy. The tests run when `DOCKWELL_TEST_DOCKER_REPO` names the fixture. CI sets it, and fails the job if any of them skips. The tests:
       - upgrade within a major with live-restore on and off;
       - check `StartedAt`;
       - bring back running and paused services from the snapshot and leave a stopped one stopped;
       - leave an external container with `restart: no` down and listed;
       - fail an engine that won't start, with the command to go back, and keep the server held.
   - e2e: `web/e2e/fleet-docker-upgrade-flow.ts` on the stand's fake package manager:
     - pick three servers and a version;
     - review the plan with its inventory and downtime lines;
     - apply and watch the waves;
     - see the gate hold one step until **Check again**, and one failure stop the rest.

     Shots on desktop and phone.
2. **Slice 2: moving replicas, pool limits, the rules for reboots and installs, and dnf.**
   - What it does:
     - the `drain` option on `PlanDockerUpgrade`, with the reboot's semantics;
     - `per_pool`;
     - the wave rules and the gate for reboots and for installs that restart Docker, in plans made after it lands;
     - dnf, with its own simulation (`dnf --assumeno`), version pinning, transaction history for recovery (`dnf history`), and the same package-set check.
   - Proto: `FleetRollout.per_pool` 763.
   - Packages: `internal/revision` (drain before waves, pool rule, the rules for other host steps), `internal/agent/updates` (dnf), `internal/control/changes`, panel rollout row.
   - Tests:
     - engine tests for pools and for an install and a reboot planned after the slice getting the same waves, while ones planned before keep theirs;
     - a drain with no server outside the change, refused with why;
     - unit tests on recorded `dnf list --showduplicates` and `dnf history` output from AlmaLinux 9 and Fedora;
     - a real-Docker test on an AlmaLinux 9 systemd container, with its own fixture, required in CI as in slice 1.
   - e2e: the slice 1 flow gains a pool of three and shows one server per wave, with the reason.
3. **Slice 3: SSH key rotation, and the SSH card on changes.**
   - What it does: sections 7 and 8, including:
     - the three modes;
     - the per-server proof and its evidence rules;
     - the `PK_OK` pre-check;
     - receipts, preconditions, resume, expiry and undo;
     - the CLI's `--prove` and `--new`;
     - the panel card and callout;
     - the server page's SSH card on this change, with `EditServerSshKey`'s direct write removed.
   - Proto: `PlannedResource` and `PlanStep` 761, `ChangeSummaryKind` 761, agent `Hello.ssh_key_rotation` 761, `DesiredResource.ssh_keys` 763, the proof's stream message 764. `EditServerSshKey` is marked deprecated, and its handler refuses writes, pointing to the change.
   - Packages: `internal/agent` (the rotation step, receipts, the pre-check, the proof, reusing `ssh_keys.go` and `ssh_proof.go`), `internal/control/changes` (`PlanSshKeyRotation`), `internal/control/firewall` (events, and the direct write removed), `internal/cli` (the proof login), panel.
   - Tests, in CI's Docker job against real OpenSSH in a container with journald, required as in slice 1:
     - a proof with the right key passes, and a session without the fingerprint in the log doesn't;
     - several identities in an agent exhausting `MaxAuthTries` without `IdentitiesOnly`, and passing with it;
     - a restricted kept key (`from=`, `command=`, `restrict`) refusing removal;
     - MFA (`AuthenticationMethods publickey,keyboard-interactive`) refusing removal;
     - a server whose logs don't name fingerprints offering Add only;
     - a pre-check "no" taking the added key off;
     - expiry removing an unproven key and nothing else;
     - a file changed between steps stopping the step;
     - a resume after an agent restart doing nothing twice;
     - the last unrestricted key never removed;
     - each refusal (root with `PermitRootLogin no`, `AuthorizedKeysCommand`, a symlinked file, an Ansible header, `chattr +i`);
     - undo restoring the exact lines and refusing a changed file;
     - an open session signed in with the old key surviving;
     - the single-server card's removal resting on a password route.
   - e2e: `web/e2e/fleet-ssh-keys-flow.ts`:
     - pick servers and an account, paste a key, review the plan, apply;
     - see each server wait for its proof, have the stand's proofs arrive, and watch the count rise;
     - undo.

     Shots on desktop and phone.

A manual **Go back** for tested Docker version pairs (section 4) is a later slice, not planned here.

### Open questions

1. **Generating key pairs.** Recommendation: keep it out. If people ask, generate in the CLI only, with `ssh-keygen`, never on the control server.
2. **Switching from `docker.io` to Docker's repository.** Recommendation: a later action that adds the repository and replaces the packages, with the same inventory and gates.
3. **Turning on live-restore.** Recommendation: offer it in Docker settings (ADR 0107) with its own restart, rather than in this action.
4. **Keys for everyone with server access,** as the mock's card says. Recommendation: a later record, once Dockwell keeps people's public keys on their profiles. This record rotates the keys of one named account.
5. **Binding every root change's passkey to its fingerprint.** These two actions do it first. Recommendation: move `STEP_UP_ACTION_APPLY_ROOT_CHANGE` to the fingerprint for every root change in its own change.

## Alternatives considered

- **Docker upgrades as OS updates of Docker's packages only:** already possible, but with no version choice, no inventory of what stops, and no wave rules or gates for replicas. The new action reuses the same simulation and adds those.
- **Automatic downgrade when the engine doesn't come back:** it looks safe, but Docker doesn't promise that an older engine can read what a newer one wrote. A wrong automatic downgrade can lose containers' state on a server nobody is watching. A held server with the exact command is slower, and it's honest.
- **Bringing back whatever Docker reports as stopped:** Docker's events can't tell a restart's stop from a person's. A snapshot taken before the install can.
- **Draining every server by moving its replicas, then moving them back:** two rollouts per server, and a fleet-wide upgrade has nowhere to move to. Taking replicas out of the ingress lists, behind a gate that checks another replica is healthy, covers a restart of under a minute. Moving stays an option.
- **Switching databases over automatically before the primary's restart:** a connected promotion is safe, but going back seeds a whole new replica. The upgrade states the write pause, pauses failover, and offers **Promote replica** one click away.
- **Turning on live-restore for the upgrade:** it needs a restart of its own and holds only across patch releases.
- **Proving a key with `PK_OK` alone:** sshd answers it before `AuthenticationMethods`, PAM, a key's own options and the account rules have their say. It stays a pre-check.
- **One proof on the canary for the whole fleet:** each server's sshd, PAM and `Match` blocks can differ, so a login on one says little of another. With the CLI signing in by itself, a proof per server costs the person nothing.
- **Dockwell-generated key pairs:** see section 7.

## Consequences

- Docker upgrades become a fleet action with a version choice, an inventory of what stops, availability gates, and health checks. A failed engine holds its server for a person, rather than being downgraded on a guess.
- Installs that restart Docker, and reboots, get the same wave rules and gates in plans made after slice 2.
- A fleet-wide Docker upgrade takes at least as many waves as the largest replica set or pool, one server per pool per wave by default. That's slower, and it's what keeps a service up.
- Databases still stop writes for a primary's restart, unless someone promotes the replica first.
- A control server whose store runs in its own Docker can't have Docker upgraded from Dockwell.
- SSH key rotation takes a real login with the kept key on every server that loses a key. From the CLI, that's automatic; from the panel, it's a command per server. Servers without logs that name keys can only gain keys.
- Every key edit, the single-server SSH card included, becomes a change with a plan, a receipt and an undo.
- Accounts whose keys something else manages are left out and named, so Dockwell never fights a configuration manager.
- CI gains real-Docker tests that upgrade Docker inside systemd containers from fixtures fetched once, and a real-OpenSSH test for the proof and receipts. Each fails the job if it skips.
