# 0140. Fleet Docker upgrades and SSH key rotation

- Status: Proposed
- Date: 2026-12-16

## Context

The PRD's Fleet row "Fleet actions across a tag selector in canary waves: OS patches, Docker and agent upgrades, SSH key rotation" (P1) is built in part. [ADR 0094](0094-fleet-actions.md) gave OS updates, system service actions, reboots and agent upgrades a set of servers, waves, a pause and stop on failure. A dedicated Docker upgrade and fleet SSH key rotation are missing. The mock `Fleet-Action.dc.html` draws both as action cards: "Upgrade Docker, restarts containers on each server" and "Rotate SSH keys".

What exists already:

- **Docker's packages can be installed today as OS updates** ([ADR 0043](0043-package-updates-on-a-server.md), [ADR 0064](0064-a-change-on-a-server-installing-updates-and-rebooting.md)).
  - `internal/agent/updates` marks `docker-ce`, `docker.io`, `docker-engine`, `moby-engine`, `containerd.io`, `containerd` and `runc` as restarting Docker.
  - The plan lists each service that stops. It says containers keep running only when live-restore is on and the engine stays on its `major.minor` (`samePatchLine`).
  - After the restart, the step waits up to 2 minutes for each service to be healthy, and lists what stayed down. It starts nothing itself.
  - The install offers whatever the package manager has. It can't pick a version, and the plan has no waves rule for replicas.
- **Docker settings** ([ADR 0107](0107-docker-inventory-and-changes-on-a-server.md)):
  - They read `live-restore` and don't change it.
  - The daemon editor refuses a restart on a Swarm node.
  - A stopped Dockwell container runs with an effective restart policy of `no`, and the agent keeps the configured policy by Engine ID.
  - `internal/docker` reads `SecurityOptions` (`Rootless()`) and requires API 1.41 (Docker 20.10) at least.
- **The scheduler** ([ADR 0118](0118-a-small-scheduler-replicas-pools-cordon-and-drain.md)) places one replica per server, by pool labels. It can cordon and drain a server, and a reboot can drain first (`PlanRebootRequest.drain`) to servers the change doesn't reboot.
- **Fleet ingress** ([ADR 0120](0120-fleet-ingress.md), [ADR 0129](0129-fleet-upstream-identity-and-live-upstreams.md)):
  - It takes a replica out of every ingress's list before a step replaces it (`Engine.SetReplicaDrain`, up to `DrainFor`, 30 s).
  - It checks that a server serves each fleet domain with an HTTPS request from the control plane to the server's public address, as a visitor's would be.
- **Builders** hold their server against anything that restarts Docker ([ADR 0122](0122-fleet-builders-and-image-distribution.md)).
- **Database failover** ([ADR 0137](0137-automatic-database-failover.md)):
  - It pauses while a `Reboot`, `InstallUpdates` or `AgentUpgrade` step applies on the primary's server.
  - A connected **Promote replica** switches over with no data loss, and a failback seeds a fresh volume ([ADR 0119](0119-postgresql-read-replicas.md), [ADR 0123](0123-sql-and-key-value-read-replicas.md)).
  - An armed primary runs with restart policy `no`. The agent's own supervisor starts it again after a Docker restart, and only through its lease check (`GuardStart`).
- **SSH keys** ([ADR 0052](0052-a-servers-firewall-ssh-and-fail2ban.md)):
  - `ListServerSshKeys` and `EditServerSshKey` add or remove one public key for one account on one server, with a passkey, in the standard `~/.ssh/authorized_keys` only.
  - Removal is refused unless another unrestricted key stays and the account can still sign in with a password.
  - The edit is a direct call with an audit event (`ssh.key_add`, `ssh.key_remove`), not a change with a plan.
  - An edit holds `access.Manager.HoldSSHKeys`, the access manager's mutex, for the length of one write. It's refused while an SSH access change is being tested or restored.
  - **The SSH settings trial's proof** (`internal/agent/ssh_proof.go`) finds the session two ways:
    - by its kernel socket (`SSHConnections`, through `sshReader.sessions`), with its account, peer, listener (`matchingSSHAddress`) and start;
    - by its process: the challenge's shell must descend from that socket's sshd monitor (`sshChallengeRunning`).

    `checkSSHAuthentication` then matches a journal entry from root's sshd (`_UID=0`, `SYSLOG_IDENTIFIER` `sshd`, `sshd-session` or `sshd-auth`) to the session's peer address and port, after the trial began.
- **The panel can be reached without Caddy:** `ssh -L 7600:127.0.0.1:7600` to the control server, signing in with a code, a recovery code or `dockwell recover` (`docs/security/ingress.md`).
- **Passkeys for changes.** A change that is as good as root asks for `STEP_UP_ACTION_APPLY_ROOT_CHANGE`, whose proof binds the change's ID and the fingerprint of the reviewed plan.

The agent never uses SSH. The SSH keys here belong to the people and tools that sign in to the servers.

## Decision

### 1. Two new fleet actions, each a change over a set

- **`PlanDockerUpgrade` and `PlanSshKeyRotation`** join `ChangeService`. Like the actions in ADR 0094, each takes `server_ids` or a `selector` and a `FleetRollout`. Each is an edit of every server's host that makes no revision, with a plan per server, waves, a fingerprint and Activity. One server is a set of one.
- **A server that's offline at planning isn't in the change,** and the plan names it in a note, as ADR 0094 does.

### 2. Docker: what is upgraded, and from where

- **apt first.** Slice 1 upgrades Docker on Debian and Ubuntu with apt.
  - Slice 2 adds dnf on AlmaLinux 9, Rocky 9, RHEL 9 and Fedora. It upgrades installed RPMs only and refuses every new package, including new dependencies. At apply, dnf downloads the exact pins with `--downloadonly`, then simulates and installs with `--cacheonly` against the same repository metadata.
  - apk (Alpine) is refused, as Alpine ships one Docker per release.
- **The agent reports how Docker was installed** (`DockerInstall`, on `DockerServerSummary` and in the plan):
  - **Docker's repository:** `dockerd` belongs to `docker-ce`, from an apt repository that carries more than one `docker-ce` version. The plan names that repository's host, `download.docker.com` or a mirror.
  - **The distribution's package:** `docker.io` follows the distribution's own release. The action offers only the newest version that the distribution's configured origins have (the release, `-updates` and `-security`), with no choice of version. A backport is used only where apt already pins the server to it.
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
- **The transaction, and what it may touch:**
  - **Docker's repository:** `docker-ce` and `docker-ce-cli` go to the version chosen. `containerd.io` and whichever of `docker-buildx-plugin`, `docker-compose-plugin` and `docker-ce-rootless-extras` are already installed go to the newest version in the same repository.
  - **The distribution's package:** `docker.io` goes to the distribution's newest. Whichever of `docker-cli`, `containerd`, `runc`, `docker-buildx`, `docker-compose-v2` and `tini` are installed go with it, to the newest versions from the same origins.
    - A package that isn't installed is allowed only when the new `docker.io`, or one of those packages, `Depends` on it, it comes from the same distribution origin, and the plan lists it as new. That's how a distribution's point release splits a package.
    - A `Recommends` is never installed (`--no-install-recommends`).
  - **Anything else is refused.** Nothing is removed (`--no-remove`). A simulation that would add, remove or upgrade any package outside that set is refused, naming the packages.
- **The plan is the simulation,** as in ADR 0064. The agent simulates the exact command with `name=version` pins, and the plan lists each package from one version to the next. The step simulates again as it starts, and refuses if anything differs.
- **Each server's row says the change and what stops:** "web-1: Docker 27.3.1 to 27.5.1 · 7 Dockwell services and 2 other containers stop for about 40 s". The time comes from the last Docker restart measured on that server, and is left out before one has been measured. The fleet summary reads "12 servers to 27.5.1, 3 already run it, 1 can't (static install)".

### 3. Downtime

- **The plan lists everything the restart touches, per server.** The agent reads it at planning time and again as the step starts. A difference that changes what stops refuses the step, to plan again.
  - Each container on the server, by Engine ID, with its state (running, paused or stopped) and its effective restart policy. Each is marked as a Dockwell service's, with the service, or as one Dockwell doesn't manage.
  - For a container Dockwell doesn't manage, whether Docker will start it again. One with `no`, or `on-failure` that ended cleanly, stays down.
  - The members of each Compose project, by project.
  - Volumes whose driver isn't `local`. A plugin-backed volume the agent can't verify is refused: it may not mount again after the restart.
  - The build cache, which survives a restart. Builds running on the server are held, as ADR 0122 holds them.
- **Live-restore isn't changed by this action.** It's read-only in Docker settings (ADR 0107). Turning it on needs a restart of its own, and Docker keeps containers running only across patch releases.
  - The plan says containers keep running only when all of these hold: live-restore is on, the upgrade stays on the same `major.minor`, and the transaction upgrades neither containerd nor runc. The plan says so in those words.
  - After the restart, the step checks that each container's `StartedAt` hasn't changed.
  - Otherwise every container on the server stops, and the plan says so.
- **What comes back after the restart is reconciled by container, from a record made before:**
  - Just before the install, the agent writes into the step's receipt (section 4) each container's Engine ID, its state, and its effective and configured restart policies. The record is immutable once the install begins.
  - While the step runs, the agent's own desired-state reconcile (ADR 0054) leaves the server alone, as it does under a reboot's busy mark. Nothing creates or replaces a container there meanwhile.
  - After the restart, the agent goes through the record by ID:
    - **Was running:** a Dockwell container that isn't running is started again, by its ID, never made anew.
    - **Was paused:** started again, then paused again.
    - **Was stopped:** stays stopped. One that Docker started anyway is stopped again, and the step says so.
    - **A protected database primary** (ADR 0137) isn't started by the upgrade at all. The database's own supervisor starts it, through `GuardStart` alone, once its lease check passes. The upgrade waits for that, within the health window. A primary that `GuardStart` holds back fails the step, which names the database.
    - **Containers Dockwell doesn't manage** are left to Docker. Any that stay down are listed on the step, and Dockwell doesn't start them.
  - **A container the record doesn't hold** for a Dockwell service on this server, under a new ID, is never started. It would be a replacement that nobody reviewed. The step fails and names it, and the server stays held.
  - **A container in the record that's gone** fails the step too, naming it.
- **Per service on the server, when containers stop:**
  - **A replicated service stays where it is.** Its replica on this server leaves every ingress's list first (`SetReplicaDrain`, as a rollout does), and comes back once it's healthy.
    - The drain fails closed: if connections to the replica remain past the bound, the step fails, as ADR 0129's drain does, and nothing is restarted.
    - The plan names each such service: "api keeps serving from web-2 and web-3". That claim rests on the gate in section 5.
  - **Moving replicas off first** (`drain`, off by default) comes in slice 2, as `PlanRebootRequest.drain` does: the scheduler moves replicas it placed to servers outside the change, before the first wave. It's offered only when such servers can take them. By default nothing moves, because a fleet-wide upgrade leaves no server outside the change, and moving twice costs two rollouts for a restart of under a minute.
  - **A service with one instance has its downtime stated:** "files stops while Docker restarts on web-1". The person applying accepts it.
  - **A database primary stops for the restart and comes back** through its supervisor, as above.
    - Writes stop meanwhile, and the plan says so.
    - The step is added to ADR 0137's list of steps that pause automatic failover (`Reboot`, `InstallUpdates`, `AgentUpgrade`, and now `DockerUpgrade`), with its grace period.
    - Beside each primary with a replica, the plan offers **Promote replica**, which opens that database's own switchover plan. The upgrade never promotes by itself, because a failback costs a full seed.
    - A primary and its standby are never in the same wave (section 5). On the standby's turn, the plan says that the primary's writes wait.
  - **Caddy on the server stops with Docker,** and every connection established through this server's ingress drops, WebSockets and uploads included. The plan says so. Domains fall into two kinds:
    - **A fleet domain** keeps serving through another verified ingress. With only one ingress, the plan names the domain and says the step cannot pass the gate. The operator can add an ingress or review a new plan explicitly accepting downtime for that domain. The fingerprint covers that choice and the placement. A failed check on another ingress never offers this exception.
    - **A domain served only from this server, not a fleet domain,** goes down for the restart. The plan names it with its downtime, which the person applying accepts.
- **The server is held** while its step runs, as an install that restarts Docker is held: no other change runs steps on it, and builds wait (ADR 0122).

### 4. Running the upgrade, health and no automatic downgrade

- **Before dispatch:**
  1. The control plane records the step as started.
  2. The agent writes a receipt in its data folder, with the change, the step, the packages and their versions before and after, and the container record (section 3).
  3. Only then does the install begin.

  A control plane or agent that restarts mid-step reads the receipt and resumes. It never runs the install twice.
- **Local recovery is the agent's.** The agent runs the install outside its own service, as an agent upgrade does (`systemd-run --collect`). It waits for the engine, reconciles the record, and writes the result into the receipt. None of this needs the control plane.
- **Health is the control plane's,** read once the agent reports. Healthy after means all of these:
  1. the engine answers `/_ping`, and `/version` says the version asked, within 2 minutes of the install ending;
  2. the storage driver and snapshotter are as they were;
  3. the agent's Docker client has reconnected and sent a fresh inventory;
  4. every container in the record is in its recorded state, by ID, and each running Dockwell service is healthy by `HealthService`;
  5. each route the server's ingress serves passes fleet ingress's serving check, and each replica taken out of the ingress lists is back in them.

  **Amendment for slice 1.** The plan names failing or uncheckable services and routes. Immediately before draining, the control plane records which checks pass. Only those must pass again within 5 minutes of engine readiness. After a slow recovery or a control plane restart, allow at least 2 minutes from the start of the checks, within the step's 15-minute limit. Skip plain HTTP routes. Tunnel-only routes are checked through their tunnel or skipped. A new app, upstream or route failure appears on the step and stops later waves even with `keep_going`. The server remains available for a fixing deploy.
- **The hold outlasts the clock.** The step's limit is 15 minutes, as `RebootLimit`. But the server stays held while its package transaction is still active, past 15 minutes if it must, as the agent's receipt says.
- **A timeout stops the change, whatever `keep_going` says.** A step past its limit, or one whose transaction is still active, fails the change. No other server's step starts and no later wave runs.
- **Every failure stops a Docker upgrade.** Steps already dispatched finish reporting their results. No further step starts, even if a client supplied `keep_going`. The change names each server that failed.
- **No automatic downgrade.** Docker doesn't promise that an engine can go back over the data a newer one has touched.
  - **When the engine doesn't come back,** the step fails, and the server stays held. The step says what happened, with the engine's last log lines, and the exact command the agent would run to go back:

    `apt-get install --allow-downgrades docker-ce=5:27.3.1-1~debian.12~bookworm docker-ce-cli=5:27.3.1-1~debian.12~bookworm containerd.io=1.7.22-1`
  - **Releasing the hold takes a fresh check.** Only an active transaction, unreadable receipt, unresponsive or wrong engine, changed storage driver or snapshotter, or missing or replaced container ID keeps a server held. **Release hold** verifies those facts again, accepting the requested version or the recorded original after manual recovery.
  - **When only the apps' health fails,** the newer engine stays. A downgrade would restart everything again, for what is often the app's own fault.
  - **A manual Go back may come in a later slice,** only for version pairs the project has tested as compatible. It would also need the storage driver and snapshotter verified unchanged, every package for the earlier version cached, and a recent backup of the affected volumes. Anything else says it can't go back.

### 5. Waves and availability

- **Canary, batch size and pause are as in ADR 0094.** The wave builder then keeps apart what must not go down together, as a deterministic greedy partition:
  1. Servers are taken in the rollout's order: the canary, then by name.
  2. Each server joins the earliest wave after the canary that has room under the batch size and holds nothing it conflicts with. A server that fits nowhere starts a new wave.
  3. Every wave has at least one server, so there are never more waves than servers.
- **Two servers conflict when they share:**
  - a replica of the same service (ADR 0118);
  - a database's primary and its replica, either way;
  - the ingress servers of a fleet domain;
  - a pool (`pool:` label), counted against `FleetRollout.per_pool`. That's a positive number, 1 by default, and is checked from slice 2.
- **The plan freezes the rules and what they found:**
  - its waves, and what each server was held back for ("web-2 waits for web-1: both run api");
  - the version of the rules (`Plan.wave_rules`);
  - the conflicts themselves: which servers share which service, database pair, domain or pool;
  - each server's availability prerequisites: the services whose other replicas must be healthy, and the fleet domains whose other ingress must serve.

  The fingerprint covers all of it.
- **Stale plans and started changes are handled apart:**
  - **An unapplied plan** made under older rules, or whose conflicts no longer match the fleet at apply, is refused, to plan again. It's never regrouped.
  - **A change that has started** keeps the waves and fingerprint it stored, as ADR 0094's resume does.
- **Checked again as it runs:**
  - Topology and health are checked again at apply, and before each wave.
  - A conflict the plan didn't hold, as after a scale or a new replica, holds the change for a person and says what changed.
  - So does a server in the coming wave whose prerequisites don't hold.
- **An availability gate also runs before each server's step,** whatever `keep_going` says:
  - every service with a replica on this server has a healthy replica on another server right now;
  - each fleet domain this server serves has another ingress that passes the serving check (ADR 0120), an HTTPS request from the control plane as a visitor's would be. The only exception is a domain with one ingress whose downtime the reviewed plan explicitly accepts.

  When either fails, the step doesn't start. The change waits for a person, and the step says what failed, with **Check again** and **Stop**. Nothing is restarted on a guess.
- **The same rules and the gate apply to every fleet step that stops a server's containers:** a Docker upgrade, an install whose plan restarts Docker without keeping containers running, a system service action that restarts Docker, and a reboot. A rule is about what stops, not which action stops it. This holds only for plans made after the slice lands. A plan made before keeps the waves it was reviewed with.
- **A set whose rules leave one server per wave** says so on the rollout row, with how many waves that makes.

### 6. The control server

- **It goes last, in a wave of its own,** as ADR 0094 already orders it, and is never the canary.
- **Its store must be shown to be independent of its Docker.** Today the control plane knows only its store's backend and connection address, which can't tell whether PostgreSQL runs in this server's Docker behind a proxy or a published port. So the agent on the control server checks before planning, and again as the step starts.
  - **SQLite is independent.**
  - **PostgreSQL** is independent only when every address its connection resolves to passes these checks:
    - **Off this server:** an address that isn't loopback and isn't one of this server's own interface addresses, outside every Docker network's subnet on the server, is taken as independent. The record accepts that a proxy on another machine pointing back here can't be seen.
    - **On this server:** loopback, a Unix socket, or one of this server's own addresses is independent only when the listening socket's owning process is shown to be a host process. That means it isn't `docker-proxy`, isn't in a container's cgroup, and isn't a port that a local container publishes. The agent finds the process through the socket's inode in `/proc`.
    - **In a Docker network's subnet:** always refused.
  - **Anything uncertain is refused:** a name that doesn't resolve, an address that resolves to several places, a `/proc` the agent can't read, or a process it can't place.

    "The control plane's store on cp-1 may run in Docker, so upgrading Docker there could stop the store mid-change. Upgrade Docker on cp-1 by hand in a maintenance window, or move the store off Docker."
- **What happens meanwhile, where it's allowed:**
  - The control plane is a service on the host, not a container, so it keeps running.
  - The agents keep their streams, as they connect to its own listener.
  - What reaches it through Caddy, including the panel's domain, drops for the restart. The plan says so.
  - **The plan gives the way in without Caddy,** as a failed engine can leave the panel's route down: `ssh -L 7600:127.0.0.1:7600 you@cp-1`, then sign in on `localhost:7600` with a code, a recovery code or `dockwell recover`.
  - The started step and the agent's receipt are recorded before dispatch (section 4), so the upgrade can't be lost between the two.
- **The upgrade runs on the control server only when every other server in the change has passed.** With `keep_going` on and an earlier failure, the control server isn't upgraded, and the change says why.

### 7. SSH key rotation: whose keys and how

- **What it changes:** the `authorized_keys` of one named login account, such as `deploy`, on each server of the set. The account picker lists the accounts the servers have, each with "on 12 of 14 servers". A server without the account isn't in the change.
- **Three modes, and what each does where the old key is missing:**
  - **Replace a key** (the default) adds the new key as pending, proves it on each server, then commits it and removes the old one. A server that doesn't have the old key is left out with a note. **Also add it where the old key isn't** is a choice in the plan, off by default, as that grants access the old key didn't.
  - **Add a key** adds a new key for good, with no expiry, and removes nothing.
  - **Remove a key** removes a key, and names another one that stays and is proven on each server. A server that doesn't have the key has nothing to do and isn't in the change.
- **Where the new key comes from:** pasted, or chosen as a `.pub` file. It's never a private key, as `EditServerSshKey` checks now. Ed25519, ECDSA, the FIDO `sk-` types and RSA of 2048 bits or more are taken. DSA and shorter RSA keys are refused, with why.
- **Dockwell doesn't generate key pairs.** A private half made by the control server or the browser is a secret Dockwell would hand out and couldn't account for afterwards. It would also lead people away from keys kept in an SSH agent or on a hardware token, which can't be exported at all. The CLI runs on the person's machine and uses their own `ssh-keygen` when they ask it to (`--new`), so the private half never leaves that machine.
- **Every server that loses a key needs a fresh login, on that server, with the key that stays.** The kept key is the new key when replacing, and the key that stays when removing.
  - **Why not `PK_OK`:** a `PK_OK` answer only shows that sshd would try a key. It can't show that authentication succeeds: `AuthenticationMethods`, PAM's account checks, a key's own `from=` or `command=`, `AllowUsers` and `DenyUsers`, `MaxAuthTries` and a `Match` per listener all come later.
  - **A proof is one connection, seen twice.** For each server, the plan has a one-time challenge for the account. The server's proof passes only when the agent ties a live session and sshd's own record of its authentication to the same connection:
    - **The session,** by main's checks:
      - its kernel socket from `SSHConnections` (through `sshReader.sessions`), with the account, the peer address and port, and the listener's address and port (`matchingSSHAddress`);
      - a socket start after the step began;
      - the challenge's shell descending from that socket's sshd monitor process (`sshChallengeRunning`).
    - **The authentication event:**
      - a journald entry from root's sshd only (`_UID=0`, `SYSLOG_IDENTIFIER` `sshd`, `sshd-session` or `sshd-auth`), with `checkSSHAuthentication`'s rules: accepted, by `publickey`, not a certificate, for the account, from that peer address and port, with the kept key's fingerprint;
      - extended to the process: the entry's `_PID` must be the session's sshd monitor, or the `sshd-session` or `sshd-auth` process under it, as the OpenSSH version splits them;
      - logged within 2 minutes of the socket's start.
    - **Nothing else counts.** A fingerprint line that's near in time but belongs to another connection doesn't count, and neither does a plain `auth.log` line, which lacks the origin fields.
  - **What a proof establishes, and no more:** that whoever holds the kept key can sign in as the account, over that path (that peer address, that listener), at that moment. It says nothing of another person's path or another address, and the plan says so: "Proven from 192.0.2.10 to port 22. Other addresses aren't checked."
  - **The whole connection's settings are checked.** `sshd -T -C user=<account>,addr=<peer>,host=<peer>,laddr=<listener address>,lport=<listener port>`, with the proof's own values, must:
    - allow public-key login alone (`PubkeyAuthentication yes`, and `AuthenticationMethods` `any` or with `publickey` as a whole method);
    - let the account in (`AllowUsers`, `DenyUsers`, `AllowGroups`, `DenyGroups`).

    It's run again just before removal. Otherwise removal is refused on that server, and Add is all it can take.
  - **The kept key's line has no options at all:** no `from=`, `command=`, `restrict`, `no-pty`, `expiry-time` or any other. The one exception is the `expiry-time` Dockwell sets on its own pending line (section 8), which comes off as the rotation commits, before anything is removed.
  - **The CLI does this itself,** server by server as the waves go, with the holder's SSH agent or key file (`--prove`, on by default when it has the key). It offers only the kept key (`IdentitiesOnly`), so several identities can't use up `MaxAuthTries`.
  - **The panel** shows each waiting server's command with **Copy**, and counts what's proven: "4 of 12 proven".
  - **Without trustworthy evidence,** where journald doesn't hold sshd's authentication entries with those fields, the server can only take **Add**.
  - **`PK_OK` is a cheap pre-check.** After adding the key, the agent asks the running sshd, without a signature, whether it would accept the key. A "no" takes the added key off and fails the step before anyone is asked to sign in. A "yes" proves nothing.
- **Never locking out the person doing it:** removing a key closes no session. The plan names each open session that signed in with the old key: "You're signed in to web-1 with this key. The session stays open." Where the log can't tell which key a session used, the plan says "Key unknown" for that session rather than leaving it out. A person who rotates their own key proves the new one on each server before anything is removed there.
- **The canary can't be turned off** for Replace and Remove. The API refuses `no_canary` for them, as the canary is where a wrong key is found first.

### 8. SSH receipts, recovery and refusals

- **A receipt for each account on each server.** The agent keeps one in its data folder, and the change keeps the same facts with its step. It holds:
  - the change, the step and the mode;
  - the SHA-256 of `authorized_keys` before the operation;
  - the exact lines it adds and the exact lines it is to remove, with their options and comments;
  - the challenge;
  - its phases, below.

  The exact original lines are kept sealed with the change's step, as sealed values are, and only for undo.
- **Durable phases.** Each phase is written to the receipt, fsynced, before the step goes on. Each write records the file's hash after it.
  - **`added`:** the new line is in the file, with the hash after.
    - For Replace, the line carries `expiry-time` set by Dockwell, 24 hours on.
    - For Add, it has none, as it's meant to stay.
  - **`proven`:** the proof, with its connection's identity: account, peer address and port, listener, sshd process IDs and times.
  - **`committed`:** written after the proof and the re-check of the kept key and the connection's settings, and before anything is removed. From here the rotation only goes forward. A resume finishes it; it never backs out.
  - **`removed`:** the pending line rewritten without `expiry-time`, then the old line removed. Each write has the hash after it.
  - **`expired`:** the pending line's time passed before `committed`.
- **Temporary access expires on its own.** A pending Replace key carries `expiry-time`, so sshd stops taking it at the expiry whatever happens to the file or the agent. An unrelated edit of the file can't keep an unproven key alive.
  - **Cleanup is separate.** It removes the expired line when the file's hash is the one the receipt last wrote. If someone else changed the file, cleanup leaves the line, which sshd refuses anyway, and flags it on the server's SSH card for a person: "An expired key Dockwell added is still in deploy's authorized_keys on web-4."
  - `expiry-time` needs OpenSSH 8.2 or later. Replace is refused on an older sshd, with why. Add and Remove still work there.
- **One operation at a time per account, across restarts.** Two locks work together:
  - `HoldSSHKeys` stays what it is in main: the access manager's mutex, held for the length of one write. That includes each of the rotation's writes, and it still refuses while an SSH access change is being tested or restored. Access confirmation and expiry cleanup take it the same way, briefly, so a rotation never holds it while it waits for a proof.
  - **A durable reservation** in the receipt keeps the account for the rotation from its first write until `removed` or the cleanup after `expired`. Under the mutex, every other key edit for the account, and every SSH settings change that could touch its sign-in, is refused while a reservation stands, naming the change that holds it.
  - The agent loads reservations as it starts, before it takes any key edit or trial. A reservation outlives an agent restart.
- **Exact preconditions.** Each write checks that the file's hash is the one the receipt expects: the hash before, or the hash its own last write left. If anything else changed the file, the step stops without writing, and says what changed.
- **Idempotent resume.** A step that runs again after a restart reads the receipt's phase and carries on from it. It adds the line only if it's absent, removes the old line only if it's present and unchanged, and does nothing twice.
- **Only its own lines come back off.** Before `committed`, backing out removes only the lines the operation added, matched exactly. Backing out happens on a failed pre-check, a person's **Skip** for one server, or **Stop**.
- **Undo is a fresh reviewed change.** It refuses if the file changed since the rotation left it, as its hash says, and takes the same passkey as the rotation.
  - Undoing an Add or a Remove only puts lines back.
  - Undoing a Replace restores the exact original lines first, options included, from the sealed copy. Before it takes off the line the rotation added, it needs a fresh proof, as in section 7, with a key that remains.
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
  - **Where a proof can't run:** a server whose journal doesn't hold sshd's authentication entries, or one whose settings for the connection don't let the kept key sign in alone, can only take Add (section 7).
  - **An OpenSSH older than 8.2** can't take Replace.
- **One server, one way.** Slice 3 moves the server page's SSH card onto this change, as a set of one, and removes `EditServerSshKey`'s direct write. That keeps every key edit a change with a plan, with no exception to the PRD.
  - **Add** is the Add mode.
  - **Remove** is the Remove mode, with a proven key that stays. The existing password rule stays as an alternative for a single server: a removal there may rest on the account's password sign-in instead of a proof, as today.

### 9. Permissions, audit and surfaces

- **Permissions** are the same for both actions and their undo.
  - Only an install admin or the owner can apply them in a signed-in session. An API token cannot apply them.
  - As for all root changes, the passkey proof binds the change's ID and the fingerprint of the reviewed plan.
  - A Docker upgrade also keeps the typed confirmation that ADR 0064 asks for any install that restarts Docker.
- **Audit and Activity:**
  - Each action is a change on Activity, with its waves and each server's step, and each proof with its connection.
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
    - The plan's inventory folds per server: Dockwell services, other containers, Compose projects, volumes, and the domains that wait or go down.
    - **Move replicas off first** is off by default and shown only when it can do something.
    - Servers per pool per wave defaults to 1.
  - **Rotate an SSH key:**
    - The card's line is "Replace, add or remove a key for one account".
    - The account picker defaults to the account most servers share, other than root.
    - A segmented mode control: Replace, Add, Remove.
    - The old key picker lists keys by comment and fingerprint with how many servers have each. Remove also has a picker for the key that stays.
    - The new key field takes a paste or a `.pub` file and shows its type and fingerprint as it's checked.
    - Each server that can only take Add says why, in one line.
  - **Field text:** one line of help per field at most, and refusals as a title and one sentence with their action.
  - **The running view** is ADR 0094's.
    - A rotation's servers that wait for proof show a callout: "Sign in with the new key", with each server's command, **Copy**, and the count proven.
    - A step held by the gate in section 5 shows what failed, with **Check again**.
    - A held engine shows **Release hold**.
- **Docs:** `docs/fleet.md` gains a section for each action as its slice lands.

### 10. Numbers, migration and capabilities

- **Proto block 760 to 769.** The highest used block on shared messages is 750 to 755 (ADR 0139). ADR 0138 holds 740 to 749. Nothing on main uses 760 to 899. New messages number from 1.
  - `change.proto`:
    - `PlannedResource.docker_upgrade` 760 (`HostDockerUpgrade`: install kind, repository, from, to, packages as `PackageInstall`, the inventory by container, the domains that wait or go down, whether containers keep running, and the restart time last measured);
    - `PlannedResource.ssh_keys` 761 (`HostSshKeys`: account, mode, added, removed and kept keys as `SshKey`, whether the server can take only Add and why, and open sessions with their key or "unknown");
    - `PlanStep.docker_upgrade` 760 and `PlanStep.ssh_keys` 761 (the step's progress, its receipt phase and, for a rotation, its proof's connection);
    - `RolloutWave.held` 762, a server held back to a later wave and why;
    - `FleetRollout.per_pool` 763;
    - `Plan.wave_rules` 765, the version of the wave rules, and `Plan.wave_constraints` 766, the conflicts and availability prerequisites the plan froze;
    - `ChangeSummaryKind` 760 and 761.
  - New RPCs `PlanDockerUpgrade` and `PlanSshKeyRotation`, with request messages numbered from 1.
  - `docker.proto`: `DockerServerSummary.install` 760 (`DockerInstall`).
  - `agent.proto`:
    - `Hello.docker_upgrades` 760 and `Hello.ssh_key_rotation` 761, the capabilities;
    - `DesiredResource.upgrade_docker` 762 (`UpgradeDocker`: the change, the pinned packages, the permitted package set) and `DesiredResource.ssh_keys` 763 (`SshKeyRotation`: the account, the mode, the line to add, the lines to remove, the file's hash before, the challenge, the expiry);
    - the proof's progress as a stream message at 764;
    - `Hello.control_store_independent` 767, the control server's agent's verdict on its store (section 6), with why when it isn't.
  - An agent without the capability isn't in the change, and a note says to upgrade its agent (with **Upgrade agent**).
- **No migration.** Restart times come from earlier steps, as a reboot's time does. The receipts and the sealed original lines live with the change's step, and the agent's receipts in its data folder. A slice that finds it needs a table takes the next number after main's, 0087 today.
- **The agent build** gains the upgrade unit, the version reader, the receipts, the store check and the SSH pre-check. The pre-check uses `golang.org/x/crypto/ssh`, already linked for the key parser. Nothing new is listed in `cmd/dockwell/build_test.go`. `make budgets` checks the agent's idle memory with each slice.

### 11. Slices

Each slice ships alone and leaves nothing half done.

1. **Slice 1: Docker upgrade with apt, the inventory, and the availability gates.**
   - What it does:
     - install detection and refusals;
     - the version list and choice, with storage moves refused;
     - the transaction rules for both kinds of install, with unexpected packages refused;
     - the inventory by container;
     - receipts before dispatch, and the agent's own unit that reconciles the record by ID;
     - the health checks, the hold that outlasts the clock, a timeout that stops the change whatever `keep_going` says, and **Release hold** after a fresh check;
     - failure with the command to go back, never an automatic downgrade;
     - ingress drain that fails closed;
     - the gate before each server, and the checks before each wave;
     - the wave rules for replicas, database pairs and fleet domains, frozen with `Plan.wave_rules` and `Plan.wave_constraints`;
     - ADR 0137's failover pause, with primaries left to their supervisor;
     - the control server last, with the store check and the way in without Caddy;
     - the fingerprint-bound passkey;
     - the CLI, the panel card and the plan rows.
   - Proto: `PlannedResource` and `PlanStep` 760, `RolloutWave.held` 762, `Plan.wave_rules` 765, `Plan.wave_constraints` 766, `ChangeSummaryKind` 760, `DockerServerSummary.install` 760, agent `Hello.docker_upgrades` 760, `DesiredResource.upgrade_docker` 762 and `Hello.control_store_independent` 767.
   - Packages:
     - `internal/agent/updates` (versions, the simulation for apt, the package-set rules);
     - `internal/agent` (the unit, the receipt, the container record and reconciling it, the store check, health facts);
     - `internal/docker` (install kind, `NewestTested`, `StorageMoves`);
     - `internal/revision` (the host step, the wave builder and its frozen constraints, the gate, the drain, the failover pause);
     - `internal/control/changes` (`PlanDockerUpgrade`), `internal/control/auth` (the fingerprint-bound proof), panel, CLI.
   - Tests:
     - Unit tests on recorded `apt-cache madison` and `apt-cache policy` output from Debian 12 and Ubuntu 24.04, for `docker-ce` and `docker.io`.
     - A `docker.io` point release that adds a split package as a dependency passes. A transaction that pulls in an unrelated package is refused.
     - Each refusal: a storage move, an unexpected package, a plugin volume, and a store on the control server reached through loopback, a published port, a Docker network address, or a name that doesn't resolve.
     - The wave builder's partition, its determinism and its bounds.
     - A stale `wave_rules` refused, and a plan whose conflicts changed refused before it starts, while a started change keeps its waves.
     - The gate holding a step while a service's other replica is unhealthy, and while a domain's only other ingress fails its check.
     - A fleet domain with one ingress waiting, and a local domain going down as stated.
     - A drain with open connections failing closed.
     - Resume from the receipt after a control plane restart, and after an agent restart, mid-upgrade.
     - The hold kept past 15 minutes while the transaction is active, and the change stopping with `keep_going` on.
     - **Release hold** refused while the engine still fails.
     - **On real Docker, in CI's Docker job.** The setup:
       - a privileged Debian 12 container that runs systemd as PID 1, with a writable cgroup v2 hierarchy and journald;
       - Docker's repository served locally from a fixture, which `scripts/docker-upgrade-fixture.sh <dir>` fetches once, as `scripts/ingress-tools.sh` fetches Caddy;
       - the tests run when `DOCKWELL_TEST_DOCKER_REPO` names the fixture. CI sets it, and fails the job if any of them skips.

       The tests:
       - upgrade within a major with live-restore on and off, and check `StartedAt`;
       - reconcile running, paused and stopped containers by ID;
       - refuse to start a container for a service made under a new ID during the step;
       - leave an external container with `restart: no` down and listed;
       - leave an armed primary to its supervisor and `GuardStart`;
       - fail an engine that won't start, with the command to go back, and keep the server held.
   - e2e: `web/e2e/fleet-docker-upgrade-flow.ts` on the stand's fake package manager:
     - pick three servers and a version;
     - review the plan with its inventory, its domains and downtime lines;
     - apply and watch the waves;
     - see the gate hold one step until **Check again**, and one failure stop the rest.

     Shots on desktop and phone.
2. **Slice 2: moving replicas, pool limits, the rules for reboots and installs, and dnf.**
   - What it does:
     - the `drain` option on `PlanDockerUpgrade`, with the reboot's semantics;
     - `per_pool`;
     - the wave rules and the gate for reboots and for installs that restart Docker, in plans made after it lands;
     - dnf, with its own simulation (`dnf --assumeno`), version pinning, transaction history for recovery (`dnf history`), and its own permitted package sets.
   - Proto: `FleetRollout.per_pool` 763.
   - Packages: `internal/revision` (drain before waves, pool rule, the rules for other host steps), `internal/agent/updates` (dnf), `internal/control/changes`, panel rollout row.
   - Tests:
     - engine tests for pools and for an install and a reboot planned after the slice getting the same waves, while ones planned before keep theirs;
     - a drain with no server outside the change, refused with why;
     - unit tests on recorded package lists from `dnf list --showduplicates` on AlmaLinux 9 and `dnf repoquery` on Fedora, and transaction history from both;
     - real-Docker tests on AlmaLinux 9 and Fedora 41 and 43 systemd containers, each with a local RPM repository, required in CI as in slice 1.
   - e2e: the slice 1 flow gains a pool of three and shows one server per wave, with the reason.
3. **Slice 3: SSH key rotation, and the SSH card on changes.**
   - What it does: sections 7 and 8, including:
     - the three modes;
     - the per-connection proof and the connection's settings;
     - the `PK_OK` pre-check;
     - receipts with their phases, the pending line's `expiry-time` and its cleanup;
     - the durable reservation beside `HoldSSHKeys`;
     - preconditions, resume, and undo with its proof;
     - the CLI's `--prove` and `--new`;
     - the panel card and callout;
     - the server page's SSH card on this change, with `EditServerSshKey`'s direct write removed.
   - Proto: `PlannedResource` and `PlanStep` 761, `ChangeSummaryKind` 761, agent `Hello.ssh_key_rotation` 761, `DesiredResource.ssh_keys` 763, the proof's stream message 764. `EditServerSshKey` is marked deprecated, and its handler refuses writes, pointing to the change.
   - Packages:
     - `internal/agent`: the rotation step, receipts and reservations, the pre-check, and the proof, reusing `ssh_keys.go`, `ssh_proof.go` and `ssh_sessions.go`, with `checkSSHAuthentication` extended to `_PID`;
     - `internal/agent/access`: reservations checked under `HoldSSHKeys`;
     - `internal/control/changes` (`PlanSshKeyRotation`), `internal/control/firewall` (events, and the direct write removed), `internal/cli` (the proof login), panel.
   - Tests, in CI's Docker job against real OpenSSH with journald in a systemd container, required as in slice 1:
     - **The proof:**
       - passes with the right key on the right connection;
       - fails for a session whose log entry belongs to another connection (another port or `_PID`), and for an `auth.log` line alone;
       - several identities in an agent exhausting `MaxAuthTries` without `IdentitiesOnly`, and passing with it;
       - a `Match` on the listener's address and port that turns public keys off refusing removal, found through `-C` with `laddr` and `lport`.
     - **The kept key and settings:**
       - a kept key with any option, `expiry-time` included, refusing removal;
       - MFA (`AuthenticationMethods publickey,keyboard-interactive`) refusing removal;
       - a server without sshd's journal entries offering Add only.
     - **Receipts and recovery:**
       - a pre-check "no" taking the added key off;
       - each phase resumed after an agent restart, doing nothing twice, and a resume after `committed` going forward only;
       - the pending key refused by sshd after its `expiry-time` while the file was edited by someone else, and cleanup flagging it rather than removing it;
       - cleanup removing it when the hash matches;
       - Replace refused on OpenSSH 8.1;
       - a reservation refusing another key edit and an SSH settings change, and still standing after an agent restart;
       - a file changed between steps stopping the step;
       - the last unrestricted key never removed;
       - undo of a Replace restoring the exact lines and needing a fresh proof before it removes the added one, and refusing a changed file.
     - **Refusals and the rest:**
       - each refusal: root with `PermitRootLogin no`, `AuthorizedKeysCommand`, a symlinked file, an Ansible header, `chattr +i`;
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
5. **Binding every root change's passkey to its fingerprint.** Resolved by the [amendment for root changes](#amendment-for-root-changes).
6. **Proofs from more than one path.** A proof covers one peer and one listener. Recommendation: a later option to ask for a proof from each address the plan names, for servers that people reach several ways.

### Amendment for root changes

[Issue #1232](https://github.com/Dockwell/dockwell/issues/1232) closes question 5. The target of `STEP_UP_ACTION_APPLY_ROOT_CHANGE` is now `changeID:fingerprint`. If the plan changes after review, the earlier proof cannot apply it, even when the change keeps its ID.

## Alternatives considered

- **Docker upgrades as OS updates of Docker's packages only:** already possible, but with no version choice, no inventory of what stops, and no wave rules or gates for replicas. The new action reuses the same simulation and adds those.
- **Automatic downgrade when the engine doesn't come back:** it looks safe, but Docker doesn't promise that an older engine can read what a newer one wrote. A wrong automatic downgrade can lose containers' state on a server nobody is watching. A held server with the exact command is slower, and it's honest.
- **Bringing back whatever Docker reports as stopped, or what desired state says:** Docker's events can't tell a restart's stop from a person's, and desired state can name a container made after the record. A record by Engine ID, taken before the install, says exactly what ran.
- **Draining every server by moving its replicas, then moving them back:** two rollouts per server, and a fleet-wide upgrade has nowhere to move to. Taking replicas out of the ingress lists, behind a gate that checks another replica is healthy, covers a restart of under a minute. Moving stays an option.
- **Switching databases over automatically before the primary's restart:** a connected promotion is safe, but going back seeds a whole new replica. The upgrade states the write pause, pauses failover, and offers **Promote replica** one click away.
- **Turning on live-restore for the upgrade:** it needs a restart of its own and holds only across patch releases.
- **Trusting the control store's configured address:** a published port or a local proxy hides a store in this server's Docker. Checking the listening socket's process is what can tell, and anything it can't place is refused.
- **Proving a key with `PK_OK` alone:** sshd answers it before `AuthenticationMethods`, PAM, a key's own options and the account rules have their say. It stays a pre-check.
- **Matching a proof by fingerprint and time:** two connections near in time can be confused. Tying the socket, the process and the journal's `_PID` to one connection can't be.
- **One proof on the canary for the whole fleet:** each server's sshd, PAM and `Match` blocks can differ, so a login on one says little of another. With the CLI signing in by itself, a proof per server costs the person nothing.
- **Holding `HoldSSHKeys` for the whole rotation:** it would block access confirmation and expiry cleanup for hours while a proof waits. A durable reservation checked under the mutex keeps the account without holding the lock.
- **Dockwell-generated key pairs:** see section 7.

## Consequences

- Docker upgrades become a fleet action with a version choice, an inventory of what stops, availability gates, and health checks. A failed engine holds its server for a person, rather than being downgraded on a guess.
- What comes back after a restart is exactly what ran before, by container. A replacement nobody reviewed is never started.
- Installs that restart Docker, and reboots, get the same wave rules and gates in plans made after slice 2.
- A fleet-wide Docker upgrade takes at least as many waves as the largest replica set or pool, one server per pool per wave by default. That's slower, and it's what keeps a service up.
- Databases still stop writes for a primary's restart, unless someone promotes the replica first.
- A control server can have Docker upgraded from Dockwell only when its store is shown to be outside that Docker. Otherwise it's refused, with the way to do it by hand.
- SSH key rotation takes a real login with the kept key on every server that loses a key, tied to one connection. From the CLI, that's automatic; from the panel, it's a command per server. Servers without sshd's journal entries can only gain keys, and Replace needs OpenSSH 8.2.
- A pending key expires in sshd by itself, so an interrupted rotation never leaves unproven access behind.
- Every key edit, the single-server SSH card included, becomes a change with a plan, a receipt and an undo.
- Accounts whose keys something else manages are left out and named, so Dockwell never fights a configuration manager.
- CI gains real-Docker tests that upgrade Docker inside systemd containers from fixtures fetched once, and a real-OpenSSH test for the proof, receipts and expiry. Each fails the job if it skips.
