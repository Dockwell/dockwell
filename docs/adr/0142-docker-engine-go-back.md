# 0142. Going back after a fleet Docker upgrade

- Status: Proposed
- Date: 2026-12-17

## Context

[ADR 0140](0140-fleet-docker-upgrades-and-ssh-key-rotation.md) made Docker upgrades a fleet action and refused any downgrade. Its section 4 left one door open: "A manual Go back may come in a later slice, only for version pairs the project has tested as compatible. It would also need the storage driver and snapshotter verified unchanged, every package for the earlier version cached, and a recent backup of the affected volumes. Anything else says it can't go back." This record decides that slice.

What exists on main today:

- **The upgrade's receipt** lives in the agent's data folder, at `engine-upgrades/engine-<hash of the change ID>/receipt` (`internal/agent/docker_upgrade.go`). It holds the reviewed `HostDockerUpgrade`: the install kind and repository, `from` and `to`, the pinned package transaction, the container record by Engine ID, the volumes, and the storage driver and snapshotter read before the install. An `active` marker keeps the server held across agent restarts.
- **The package rules** (`internal/agent/updates/docker.go`, `docker_dnf.go`):
  - apt pins each package with `name=version`, simulates the exact command twice, refuses any removal (`--no-remove`) and any package outside the permitted set, and refuses a version that would go backwards (`dpkg --compare-versions … gt`).
  - dnf downloads the exact pins with `--downloadonly` at apply, then simulates and installs `--cacheonly`, with the unit's name as the transaction's comment. The dnf5 branch (`t3/1232-dnf5`, PR #1239) extends this to Fedora's dnf5.
  - Nothing keeps the packages of the version that was replaced. apt's cache may hold them, until something cleans it. dnf's staged RPMs are the new ones.
- **When the engine doesn't come back,** the step fails and the server stays held. It shows the engine's last journal lines and a command to go back by hand: `apt-get install --allow-downgrades docker-ce=… docker-ce-cli=… containerd.io=…` (`recoveryCommand`), or `dnf history undo <id>` only when the last history entry carries this unit's comment (`DockerRecovery`). `docs/fleet.md` tells the person to check backups and storage before considering it.
- **Release hold** (`ManageDockerUpgrade`, action `release`, audited as `docker_upgrade.manage`) verifies the receipt, an ended transaction, the engine version, the storage driver and snapshotter, and every recorded container ID. It accepts either the requested version or the recorded original after manual recovery.
- **Storage moves** (`internal/docker/upgrade.go`): `StorageMoves` lists the version moves known to drop a driver (devicemapper and aufs at 25, overlay at 29). `CheckStorage` refuses them before the install. `NewestTested` is 29.
- **Backups of volumes** ([ADR 0033](0033-backups-of-volumes-and-databases.md)) copy a Dockwell volume to a plain `.tar.gz`, or dump a known database, and can be restored. Volumes Dockwell doesn't manage have no backup in Dockwell.
- **Root changes** take `STEP_UP_ACTION_APPLY_ROOT_CHANGE`, whose target is `changeID:fingerprint` since #1236 ([ADR 0140's amendment](0140-fleet-docker-upgrades-and-ssh-key-rotation.md#amendment-for-root-changes)).

What Docker and containerd promise, and don't:

- **Docker promises no downgrade.** Its install pages show how to install a chosen version, and its daemon and storage pages describe upgrades only. Nothing says an older engine can read what a newer one wrote under `/var/lib/docker`.
- **Live restore holds across patch releases only.** "Live restore is only supported when installing patch releases (`YY.MM.x`), not for major (`YY.MM`) daemon upgrades." And: "If you skip releases during an upgrade, the daemon may not restore its connection to the containers." ([Docker docs, live restore](https://docs.docker.com/engine/daemon/live-restore/)).
- **The image store hides what the other store holds.** "The containerd image store is the default storage backend for Docker Engine 29.0 and later on fresh installations." An upgraded install keeps overlay2 until someone turns the containerd store on. When they do, "existing images and containers from the overlay2 driver remain on disk but become hidden", and they "reappear if you switch back" ([Docker docs, containerd image store](https://docs.docker.com/engine/storage/containerd/)). So a switch in either direction makes containers disappear from the engine's view without deleting them.
- **An unknown key in `daemon.json` stops the engine.** `dockerd --validate` reports "the following directives don't match any configuration option: unknown-option" with exit code 1, and a daemon that finds a conflict between its flags and the file "fails to start" ([dockerd reference](https://docs.docker.com/reference/cli/dockerd/)). A key that a newer engine accepts, written while it ran, can keep an older engine from starting at all.
- **containerd supports going forward only.** Its `RELEASES.md` says "Upgrades are supported for sequential minor releases", "Patch releases are always backward compatible with their minor version", and "There are no compatibility guarantees with upgrades to _major_ versions". It says nothing about downgrades. Storage and snapshot formats are "Not Covered": "Between upgrades of subsequent, _minor_ versions, we may migrate these formats." Its configuration "is automatically migrated to the latest version on each startup", and "Migrating a configuration to the latest version will limit the prior versions of containerd" ([containerd RELEASES.md](https://github.com/containerd/containerd/blob/main/RELEASES.md)).
- **Engine 29 raised the API's minimum to 1.44** (Docker 25). An engine still serves older API versions down to its minimum, with each version's own defaults.

So a Go back is safe only where Dockwell has shown it to be, for a named pair of versions, on a named distribution, with the state the newer engine wrote kept to what that test covered.

## Decision

### 1. When Go back is offered

**Go back undoes one Docker upgrade on one server, and nothing else.** It takes the engine from the receipt's `to` back to its `from`, with the same package set the upgrade changed. It's offered only when every one of these holds:

1. **The upgrade was Dockwell's,** with a receipt made by an agent that has this record's slice 1, so it kept the earlier packages and their checksums (section 2).
2. **The engine still runs exactly what that upgrade installed,** by version and by package pins. An engine upgraded again since, by Dockwell or by hand, can only go back from its latest Dockwell upgrade.
3. **The upgrade's step ended with the engine answering:** `ready`, a failed health check on apps, or a held server whose engine answers. A held server whose newer engine never answered is out of scope here (open question 2).
4. **Within the Go back window,** 14 days from the engine's readiness after the upgrade (open question 1). The longer a newer engine runs, the more state it writes that an older one has to read.
5. **The pair is on Dockwell's tested list** for this server, below.
6. **Every precondition in section 3 passes,** as the agent checks them.

**The tested list.** The agent build carries `internal/docker/goback_pairs.json`, embedded and read by `docker.GoBackPair`. Each row is one tested pair:

| Field | Example | Meaning |
| --- | --- | --- |
| `distribution` | `debian:12` | `ID` and the major of `VERSION_ID` from `os-release` |
| `architecture` | `amd64` | The package architecture the test ran on |
| `install` | `docker-ce` | `docker-ce`, `docker.io` or `moby-engine` (ADR 0140's `DockerInstall.kind`) |
| `engine` | `28.5` to `29.1` | Engine major and minor, from and to |
| `containerd` | `1.7` to `2.1` | containerd major and minor, from and to, as the two package sets carry them |
| `storage` | `overlay2`, `overlayfs` | The driver and, where the containerd store is on, the snapshotter, each tested |
| `build_cache` | `kept` or `remove` | Whether the older engine read the newer engine's build cache in the test |
| `test` | `TestDockerGoBackOnRealDocker/debian-12-docker-ce-28.5-29.1` | The subtest that proves the row |
| `fixture` | `5:28.5.2-1~debian.12~bookworm`, `5:29.1.3-1~debian.12~bookworm` | The exact package versions the test used |

- **Patch levels.** A row covers every patch release of both minors. containerd promises patch releases stay compatible within their minor. Docker makes no such promise, so this is Dockwell's bet, kept honest by CI running each row on the newest patch of both minors. A patch release found to break a row gets an `except` entry naming the version, and that version is then treated as untested.
- **What proves a row.** The real-Docker round trip in section 7, run for every row in CI's Docker job. A row without its subtest, or a subtest that skips, fails the job. A unit test (`TestGoBackPairsHaveTests`) checks that every row names a subtest and fixture versions that the fixture scripts fetch.
- **Who adds a row.** A maintainer, by pull request, with the fixture versions added to `scripts/docker-upgrade-fixture.sh` or `scripts/docker-upgrade-dnf-fixture.sh`. A row is never added by hand without its test passing in that pull request's CI.
- **How it's kept current.** When `docker.NewestTested` moves to a new major, the same pull request adds rows from each minor that Dockwell has upgraded from in the last 90 days to the new one, on Debian 12, Ubuntu 24.04 and AlmaLinux 9. Other distributions get rows when someone asks and adds a fixture. The list ships with the agent, so an agent offers only the pairs its own release was tested with. The plan says which: "Tested by Dockwell 0.24 on Debian 12".
- **Never across a containerd major,** whatever a row says: containerd makes no promise for a major upgrade, so a row whose containerd moves from 1.x to 2.x is refused by `TestGoBackPairsHaveTests` unless its test also covers the containerd store and the build cache on that distribution. Rows like this are the ones most worth having, as Engine 29 brings containerd 2, so the rule asks for more proof, not none.

**Where the pair isn't listed,** Go back isn't offered, and the server's Docker card says why in one line: "Going back from Docker 29.1 to 28.5 hasn't been tested on Rocky 9." Its action is **Check again**, which reads the list from the agent after an agent upgrade.

### 2. Keeping the way back, at upgrade time

Slice 1 changes the upgrade (ADR 0140) so that a Go back is possible later.

- **The earlier packages are kept.** Before the install, after the plan's final check and before the receipt says `installing`, the agent fetches each package the transaction replaces, at its installed version, into the receipt's folder (`kept/`, mode 0700, files 0600).
  - apt: `apt-get download name=version` for each, from the repository apt installed it from. apt checks each file against the signed `Packages` index as it downloads. Where the repository no longer has the version, the file in `/var/cache/apt/archives` is used, if its SHA-256 matches the one the signed index still lists for that version (`apt-cache show name=version`). With neither, nothing is kept for that package.
  - dnf: `dnf download` of each installed NEVRA, checked against the repository metadata's checksum and the RPM's own signature (`rpm -K`).
  - The SHA-256 of each kept file, its name, version, architecture and size go into the receipt and into `HostDockerUpgrade.kept` (section 6).
- **Room first.** The kept files need their size plus 5% of the disk free, as ADR 0033's backups do. Without the room, or with any package not kept, the upgrade still runs, and its plan says so: "Going back won't be possible on web-3: 190 MB is needed to keep Docker 28.5.2's packages." The fingerprint covers it.
- **The kept files go** when the window closes, when a later Docker upgrade on the server replaces the receipt's `to`, or when a Go back ends `ready`. The agent removes them on its own and says so on the server's Activity.
- **Dockwell's containers stay readable by the earlier engine during the window.** While a window is open, the agent's Docker client creates and updates containers, networks and volumes through the earlier engine's API version, recorded in the receipt (`from_api`). The newer engine serves it, with that version's defaults. The client already gates its features by version, from `MinAPIVersion` 1.41 to `MaxAPIVersion` 1.47 and the image archive's 1.48 and 1.49 (`internal/docker`), so it behaves as it would on the earlier engine, and a container made that way only uses options the earlier engine knows. Below API 1.44 that isn't possible on Engine 29 and later, so a move from an engine older than 25 to 29 or later offers no Go back, and the plan says so.

### 3. Preconditions, each checked by the agent

The agent checks every precondition when Go back is planned, again when its step starts, and again just before the package transaction. Each failure has its own state, one line, and one fix. The plan lists every failing state, not only the first.

| State | Check | What the server says | Fix |
| --- | --- | --- | --- |
| `untested_pair` | The pair, distribution, architecture, install kind, driver and snapshotter are on the list | "Going back from Docker 29.1 to 28.5 hasn't been tested on Rocky 9." | **Check again** after an agent upgrade |
| `window_closed` | Within 14 days of the upgrade's engine readiness | "Going back closed on 30 Dec, 14 days after the upgrade." | None in Dockwell. The card links to the manual command (section 8) |
| `engine_moved` | `/version` and the installed package versions equal the receipt's `to` pins | "Docker on web-1 runs 29.1.4, not 29.1.3 as the upgrade left it." | **Go back from the latest upgrade**, where that was Dockwell's |
| `storage_changed` | `Driver` and `driver-type` equal both the receipt's before-upgrade values and the engine's now | "Docker on web-1 now uses the containerd image store. Going back would hide its images and containers." | Switch the store back in Docker settings, then **Check again** |
| `packages_missing` | Every kept file is present, or the version is still in the repository | "docker-ce 5:28.5.2 isn't kept on web-1 and its repository no longer has it." | **Add a repository** that carries it, then **Check again** |
| `checksum_mismatch` | Every kept or downloaded file's SHA-256 equals the receipt's | "The kept containerd.io package on web-1 doesn't match the checksum taken at the upgrade. Dockwell won't install it." | **Download again**, which fetches it from the repository and checks it against the same checksum |
| `engine_config_refused` | The earlier `dockerd`, unpacked from the kept package into a scratch folder (`dpkg-deb -x` or `rpm2cpio`), runs `--validate --config-file /etc/docker/daemon.json` and exits 0 | "Docker 28.5 doesn't accept the setting `firewall-backend` in daemon.json on web-1." | Remove the setting in **Docker settings**, then **Check again** |
| `containerd_config_refused` | The earlier `containerd`, unpacked the same way, runs `config dump --config /etc/containerd/config.toml` (or the package's own copy, where dpkg or rpm will put it back) and exits 0 | "containerd 1.7 can't read config.toml on web-1, which containerd 2.1 rewrote." | **Restore config.toml** from the copy the receipt kept before the upgrade (section 4) |
| `created_since` | Every container, network, volume and image created after the upgrade's engine readiness is Dockwell's and was made through `from_api` | "Container metrics-agent was created by Docker 29.1 on web-1, outside Dockwell. Docker 28.5 may not read it." | Remove it, then **Check again** |
| `build_cache` | The row says `kept`, or the server has no build cache | "Docker 28.5 wasn't tested with Docker 29.1's build cache." | **Remove build cache** (ADR 0107's reviewed plan), then **Check again** |
| `plugin` | No managed plugin (`docker plugin ls`) exists | "Plugin rclone is installed on web-1. Dockwell doesn't go back with managed plugins." | Remove the plugin, then **Check again** |
| `swarm` | The engine is in no Swarm | "Docker on web-1 has joined a Swarm since the upgrade." | Leave the Swarm, then **Check again** |
| `plugin_volume` | Every volume uses the `local` driver (ADR 0140's rule) | "Volume media uses the nfs plugin and might not mount after the restart." | Move it to a local volume, then **Check again** |
| `no_backup` | Each local volume has a finished backup taken after the upgrade's engine readiness (ADR 0033), or is in the plan's accepted list | "pgdata on web-1 has no backup since the upgrade." | **Back up now**, or, for a volume Dockwell can't back up, **Go back without a backup** (section 5) |
| `no_room` | Room for the unpacked binaries, a fresh download where needed, and the receipt | "Going back on web-1 needs 240 MB free and has 90 MB." | Free space, then **Check again** |
| `held` | No other change holds the server, and no build runs (ADR 0122) | "web-1 is held by the change Upgrade agent on pool:web." | Wait, or open that change |
| `agent_old` | The agent has the `docker_go_back` capability | "The agent on web-1 can't go back yet." | **Upgrade agent** |

- **Nothing in this list stops or changes anything.** The scratch folder with the unpacked binaries is removed when the check ends, and the binaries never run as a daemon.
- **A backup counts** when it finished, after the upgrade's engine readiness, and its record says it can be restored (ADR 0033). A failed restore drill on it ([ADR 0068](0068-restore-drills.md)) makes it not count.
- **`created_since` uses the engine's own `Created` times**, compared with `engine_ready` in the receipt, and the agent's record of what it made through `from_api`. An object Dockwell made counts as Dockwell's only if the agent's record holds its ID.

### 4. How it runs: a change with a plan

**Go back is a change with a plan and no revision,** as the upgrade is (PRD principle 2, ADR 0064, ADR 0140). Dockwell holds no desired engine version, and going back changes no spec.

- **One step per server,** a `DockerUpgrade` host step whose `HostDockerUpgrade` carries `go_back` (section 6). So everything ADR 0140 built for the upgrade's step applies, unchanged:
  - the inventory of what stops, by container, Compose project and volume, read at planning and again as the step starts, refusing on a difference;
  - the wave rules (replicas, database pairs, fleet domain ingresses, `per_pool`), frozen in `Plan.wave_rules` and `Plan.wave_constraints`, and the availability gate before each server, with **Check again** and **Stop**;
  - the ingress drain that fails closed, and `drain` to move replicas off first where servers outside the change can take them;
  - ADR 0137's failover pause, with primaries left to their supervisor and `GuardStart`;
  - the control server last, in a wave of its own, only after its store check, with the way in without Caddy;
  - the receipt written before dispatch, the transaction in its own `systemd-run --collect` unit, resume without running it twice, the container record reconciled by ID, and the hold that outlasts the 15-minute clock.
- **Every failure stops the change,** whatever `keep_going` says, as for the upgrade.
- **The transaction.** It installs exactly the kept files, by path, and nothing else.
  - apt: `apt-get install --allow-downgrades --no-install-recommends --no-remove -o Dpkg::Options::=--force-confold -o Dpkg::Options::=--force-confdef -- ./kept/docker-ce_….deb …`, simulated first with `--simulate`. A simulation that would touch a package outside the receipt's permitted set, remove anything, or leave any package at a version other than the receipt's `from` pin is refused.
  - dnf: `dnf downgrade -y --cacheonly --comment=<unit> ./kept/*.rpm`, simulated first with `--assumeno`, with the same rules.
  - A package the upgrade added as new (a `docker.io` split, ADR 0140) is removed only if nothing outside the permitted set depends on it, and the plan lists it as removed. Otherwise it stays, and the plan says so.
- **Configuration files.** Before the upgrade's install, slice 1 also copies `/etc/docker/daemon.json` and `/etc/containerd/config.toml` into the receipt. Go back never writes them on its own. With `--force-confold`, a file someone changed stays as it is, and the precondition above checks that the earlier engine reads it. **Restore config.toml** is a separate, reviewed edit of the server's host that puts back the receipt's copy, for the one case where containerd rewrote it.
- **Health after** is ADR 0140's, with `to` meaning the receipt's `from`:
  1. the engine answers `/_ping`, and `/version` says the earlier version, within 2 minutes;
  2. the storage driver and snapshotter are those of the receipt;
  3. the agent's client reconnects, and goes back to negotiating its API version normally;
  4. every container in the record made just before Go back is in its recorded state, by ID, and each running Dockwell service is healthy;
  5. each route the server serves passes fleet ingress's check, with ADR 0140's slice 1 amendment.

  It adds one check: `docker image ls` and `docker volume ls` list at least every ID listed before Go back. An image or volume the earlier engine doesn't list fails the step, and the server stays held. Nothing is pulled, made or deleted to cover it.
- **When Go back itself fails,** the server stays held, and Dockwell never makes a second automatic attempt, in either direction. The step shows:
  - what failed, with the engine's last journal lines;
  - the exact command the agent ran;
  - the exact command to return to the newer version, from the same receipt: `apt-get install docker-ce=5:29.1.3-1~debian.12~bookworm docker-ce-cli=5:29.1.3-1~debian.12~bookworm containerd.io=2.1.5-1`, or `dnf history undo <id>` when the history entry's comment is this unit's.

  **Release hold** then works as in ADR 0140, and accepts the engine at either version of the pair after a person's repair.
- **After a Go back that ends `ready`,** the receipt of the original upgrade is closed, its kept files go, and the server's Docker card says "Docker 28.5.2 · went back from 29.1.3 on 18 Dec". Upgrading again is a new upgrade change, with its own receipt and its own window.

### 5. Data loss: every way, and what prevents it

| Way data could be lost or made unreadable | Prevented by |
| --- | --- |
| The earlier engine can't read container, image or network metadata the newer one wrote | Only tested pairs (section 1). Health checks every recorded ID and every listed image and volume after. A miss holds the server, and nothing is deleted or remade |
| A container the newer engine made uses an option the earlier engine lacks | Dockwell's own are made through `from_api` during the window. Anything else made since is `created_since`, refused until removed |
| The storage driver or image store switched, hiding images and containers | `storage_changed` refuses. Health checks the driver and snapshotter after, and the server stays held |
| The earlier engine refuses `daemon.json` and doesn't start | `engine_config_refused`, with the earlier `dockerd --validate` on the actual file before anything stops |
| containerd's configuration was migrated past what the earlier containerd reads | `containerd_config_refused`, with the earlier `containerd config dump`, and **Restore config.toml** from the receipt's copy |
| containerd's metadata or snapshot formats were migrated (containerd's "Not Covered") | Only tested pairs, and a containerd major move needs the store and build cache tested too |
| The build cache is unreadable, which can keep builds or the engine from working | `build_cache`: a row says `kept`, or the cache is removed first through ADR 0107's reviewed plan. Build cache is never a volume's data |
| A volume's own files change | The engine doesn't rewrite a local volume's files. A plugin volume is refused (`plugin_volume`). A backup after the upgrade, or an explicit acceptance, is still required (`no_backup`), as the engine restart stops what writes to them |
| A database is cut mid-write by the restart | As ADR 0140: the primary stops with Docker, writes wait, failover pauses, **Promote replica** is offered, and a primary and its replica are never in one wave |
| A wrong or tampered package is installed | Only kept files whose SHA-256 equals the one taken from the signed repository index at the upgrade. A fresh download must match the same checksum |
| A partial transaction leaves the engine and containerd at mismatched versions | The simulation, the exact pins, the receipt and resume without running twice. A failure holds the server with both commands. No second automatic attempt |
| Managed plugins or Swarm state written by the newer engine | `plugin` and `swarm` refuse |
| A container that doesn't load is removed or replaced | Go back never removes, creates or replaces a container. One that's gone, or under a new ID, fails the step and holds the server, as in ADR 0140 |
| The control plane's store stops mid-change | ADR 0140's store check on the control server, which goes last |
| A container's writable layer is lost | Containers aren't recreated, and the driver can't change, so each layer stays where it is |

**Going back without a backup.** For a volume with no backup since the upgrade, the person can accept going on without one. The plan lists each such volume by name, server and size, with "No backup since the upgrade". The accepted list is part of the plan, so the fingerprint covers it, and the passkey that applies the plan is bound to that fingerprint. The audit event names each volume. Only a volume Dockwell can't back up (one it doesn't manage) can be accepted in the panel by default; see open question 5 for Dockwell's own.

### 6. Permissions, audit, API, panel and CLI

- **Permissions** are the upgrade's: only an install admin or the owner can apply it, in a signed-in session, never with an API token. The passkey is `STEP_UP_ACTION_APPLY_ROOT_CHANGE`, bound to `changeID:fingerprint` as #1236 made it. The typed confirmation ADR 0064 asks for an install that restarts Docker applies too. No new step-up action is needed.
- **Audit and Activity:**
  - The change is on Activity like any fleet action, with waves, steps and each step's preconditions.
  - A new audit action, `docker_go_back.accept_no_backup`, is written at apply for each accepted volume, with the server and volume.
  - **Release hold** keeps `docker_upgrade.manage`. **Download again** and **Restore config.toml** are host edits with their own plans, audited as changes.
  - The summary is a new `ChangeSummaryKind`, in English and zh-CN: "Go back to Docker 28.5.2 on web-1" or "Go back to Docker 28.5 on 6 servers".
- **API:** a new RPC, `ChangeService.PlanDockerGoBack`, beside `PlanDockerUpgrade`. A new RPC rather than a flag on the upgrade's request, because its input is a past change, not a version.
  - `PlanDockerGoBackRequest`: `upgrade_change_id`, `server_ids` (default every server that change upgraded and can go back), `rollout` (`FleetRollout`), `accept_no_backup` (server and volume pairs), `drain`, `summary`, and `check`, which returns each server's preconditions without making a change.
  - The plan reuses `HostDockerUpgrade` with `go_back` set, so the engine, the agent and the panel's plan rows run one code path for both directions.
  - `DockerServerSummary.go_back` says, for the server page and the fleet list, whether Go back is offered, to which version, until when, and the failing states.
- **Panel:**
  - **On the upgrade change's page,** once it has ended: a **Go back** button in the change's menu, with a line under it: "4 of 6 servers can go back until 30 Dec". It opens the plan for those servers. A server that can't is listed under the plan with its state's line and fix.
  - **On a server's Docker card:** "Docker 29.1.3 · upgraded 16 Dec · Go back possible until 30 Dec", with **Go back** in the card's menu. When it can't, the card shows the first failing state's line and its fix, and **Show all** lists the rest.
  - **The plan sheet** reads like the upgrade's, with the direction stated in each row: "web-1: Docker 29.1.3 back to 28.5.2 · 7 Dockwell services and 2 other containers stop for about 40 s". Volumes without a backup are a group of their own, each with **Back up now**, and, for those that allow it, **Go back without a backup** as a checkbox per volume.
  - **A held step** after a failed Go back shows the failure, the two commands with **Copy**, and **Release hold**.
  - Field text follows the text budget: one line of help per field at most, and each refusal a title and one sentence with its action.
- **CLI,** generated from the API and named beside `upgrade-docker`:
  - `dockwell servers go-back-docker --change chg_… [--servers web-1,web-2] [--accept-no-backup web-1:pgdata] [--drain] [--check]`
  - with the rollout flags (`--batch`, `--pause`, `--no-canary`, `--keep-going`, `--per-pool`). `--check` prints each server's states and fixes, and changes nothing.
- **Docs:** `docs/fleet.md`'s paragraph on going back (today: "Dockwell never rolls Docker back automatically") gains the Go back section with slice 2, and keeps saying that nothing goes back on its own.

### 7. Numbers, migration and capabilities

- **Proto block 780 to 789.** The highest block on main is 760 to 769 (ADR 0140). ADR 0141 holds 770 to 779, used on `t3/drains-1` (PR #1237). Nothing on main or any open branch uses 780 to 899 (checked on 2026-12-17 at `2de6af29e`). Fields added to messages that exist today take the block. New messages number from 1.
  - `change.proto`:
    - `HostDockerUpgrade.go_back` 780 (`HostDockerGoBack`: the upgrade change and step it undoes, the receipt's `from` and `to`, the pair row it rests on, each precondition with its state, the volumes with their latest backup or their acceptance, and the objects created since);
    - `HostDockerUpgrade.kept` 781 (repeated `KeptPackage`: name, version, architecture, SHA-256, size, and whether it was kept or is to be downloaded);
    - `HostDockerUpgrade.from_api` 782, the earlier engine's API version;
    - `DockerUpgradeProgress.go_back_until` 783, the end of the window, set when the engine is ready after an upgrade;
    - `DockerUpgradeProgress.return_command` 784, the command back to the newer version after a failed Go back;
    - `ChangeSummaryKind` 780.
  - New RPC `PlanDockerGoBack`, with `PlanDockerGoBackRequest` and `PlanDockerGoBackResponse` numbered from 1.
  - `docker.proto`: `DockerServerSummary.go_back` 780 (`DockerGoBack`: offered, to, until, and the failing states).
  - `agent.proto`:
    - `Hello.docker_go_back` 780, the capability, and `Hello.docker_go_back_pairs` 781, the tested list's version;
    - `UpgradeDocker.go_back` 782, the reviewed Go back, with the operations `go-back-check`, `go-back-start` and `download-again`.
- **No migration.** Receipts, kept files and copies of the configuration live in the agent's data folder. The window and the facts on the change live with its step, as the upgrade's do. A slice that finds it needs a table takes the next number after main's.
- **The agent build** gains the pair list (a few kilobytes, embedded), the precondition checks, and the unpacking of a kept package into a scratch folder with `dpkg-deb` or `rpm2cpio` and `cpio`, run as tools, not linked. Nothing new is listed in `cmd/dockwell/build_test.go`. `make budgets` checks idle memory with each slice.
- **Disk.** Kept packages for `docker-ce` with containerd and its plugins are about 150 to 250 MB a server, for 14 days. The plan states the size per server.

### 8. Slices

Each slice ships alone and leaves nothing half done.

1. **Slice 1: keep the way back, and say whether it's open.**
   - What it does:
     - the upgrade keeps the earlier packages with their checksums, and copies of `daemon.json` and `config.toml`, with the room check and the plan line when it can't;
     - `from_api` during the window, and the removal of kept files when it closes;
     - the tested list's format, `docker.GoBackPair`, and `TestGoBackPairsHaveTests`, with no rows yet;
     - every precondition in section 3 as a read-only check, on `DockerServerSummary.go_back` and in `--check` (which works before any row exists and says `untested_pair`);
     - the server card's line.
   - Proto: `HostDockerUpgrade.kept` 781 and `from_api` 782, `DockerUpgradeProgress.go_back_until` 783, `DockerServerSummary.go_back` 780, agent `Hello.docker_go_back` 780 and `docker_go_back_pairs` 781.
   - Packages: `internal/agent/updates` (download, checksums, unpacking), `internal/agent` (receipt, `from_api`, checks), `internal/docker` (pairs), `internal/control/changes` (`--check` through `PlanDockerGoBack` with `check` only), panel card, CLI.
   - Tests:
     - unit tests on recorded `apt-get download`, `apt-cache show` and `dnf download` output, a checksum that doesn't match, a version gone from the repository but in apt's cache, and a disk without room;
     - each precondition's state from a fake engine and package manager, including `created_since` for an object the agent made and one it didn't;
     - `from_api` used for a create during the window and dropped after it;
     - `TestDockerUpgradeOnRealDocker` (Debian 12) and `TestDNFDockerUpgradeOnRealDocker` (AlmaLinux 9) extended: after the upgrade, the kept files exist, match their checksums, and unpack to a `dockerd --validate` that passes.
2. **Slice 2: Go back with apt (Debian and Ubuntu).**
   - What it does: `PlanDockerGoBack` making changes, the step on ADR 0140's runner, the transaction from kept files, the extra health check, failure with both commands and no second attempt, **Download again**, **Restore config.toml**, the acceptance of unbacked volumes and its audit action, the panel's button, plan and held state, the CLI, docs, and the first rows of the tested list for Debian 12 and Ubuntu 24.04.
   - Proto: `HostDockerUpgrade.go_back` 780, `DockerUpgradeProgress.return_command` 784, `ChangeSummaryKind` 780, agent `UpgradeDocker.go_back` 782, the new RPC.
   - Tests:
     - engine tests: waves, gate and drain as for the upgrade; a precondition that fails between plan and step refusing the step; acceptance covered by the fingerprint, and a changed list refusing the passkey's proof;
     - a Go back whose engine doesn't come back, held with both commands and never retried; **Release hold** accepting either version after repair;
     - **`TestDockerGoBackOnRealDocker`**, in CI's Docker job, one subtest per Debian 12 and Ubuntu 24.04 row, on the systemd container ADR 0140 built:
       1. start containers through Dockwell's driver with its full option set, a container outside Dockwell, named volumes with files whose checksums are taken, a custom network, a build that fills the cache, and pulled images;
       2. upgrade with the slice 1 receipt, live-restore on and off;
       3. under the newer engine, create a Dockwell container through `from_api`, a volume and a network;
       4. back up the volumes, then Go back;
       5. check the engine's version, driver and snapshotter, every container by ID and state, every image and volume listed, the volumes' file checksums, the network, a build that uses the cache (for a `kept` row), and a restart of each container;
       6. then a negative pair: a `daemon.json` key only the newer engine knows is refused before anything stops.

       The job fails if any subtest skips.
   - e2e: `web/e2e/fleet-docker-go-back-flow.ts` on the stand's fake package manager: open an upgrade change, see which servers can go back and why one can't, accept one unbacked volume, apply with a passkey, and watch the waves. Shots on desktop and phone.
3. **Slice 3: Go back with dnf (AlmaLinux 9, Rocky 9, RHEL 9 and Fedora).**
   - What it does: the dnf transaction from kept RPMs, its simulation and comment, the RPM signature check, `dnf history undo` as the return command only when the entry is this unit's, dnf5 once PR #1239 has landed, and rows for AlmaLinux 9.
   - Tests: unit tests on recorded `dnf downgrade --assumeno` output from AlmaLinux 9 and Fedora, and `TestDockerGoBackOnRealDocker`'s AlmaLinux 9 subtests on the slice 2 steps, with its own fixture, required in CI.

A Go back for a held server whose newer engine never answered is not planned here (open question 2).

### Open questions

1. **The window's length.** Recommendation: 14 days. It covers the week a problem usually shows itself in, and bounds both the disk the kept packages take and how long Dockwell's containers are made through the earlier API.
2. **Going back when the newer engine never answered.** That's the case where a person most wants it, and the one with the least to check: the engine can't report its driver or what it wrote, and it may have migrated formats before it failed. Recommendation: not in these slices. Keep the held server's manual command. If wanted, a later slice reads the driver from the files, validates the configuration with the earlier binaries, and asks for a tested row that covers "the newer engine failed to start once".
3. **The earlier API during the window.** It keeps Dockwell's containers readable by the earlier engine, but new engine features Dockwell might use wait 14 days after each upgrade. Recommendation: accept it. The client already runs against engines down to API 1.41 with the same gates, so the cost is the newer features (today the image archive's 1.48 and 1.49) waiting out the window. The alternative is to refuse Go back once Dockwell has made anything since the upgrade, which closes it at the first deploy.
4. **Keeping packages by default.** About 150 to 250 MB a server for 14 days. Recommendation: on by default, with the plan's line when there's no room. An install-wide setting to turn it off can come if someone asks.
5. **Going back without a backup of Dockwell's own volumes.** The brief allows accepting no backup with a passkey. Recommendation: allow it only for volumes Dockwell doesn't manage, and offer **Back up now** for Dockwell's own, which is one click and the safer default. The owner may prefer to allow both.
6. **Which rows CI carries.** Each row costs a real-Docker round trip of a few minutes. Recommendation: the last two minors to the newest on Debian 12, Ubuntu 24.04 and AlmaLinux 9, on amd64 only. arm64 rows count only once CI runs an arm64 runner; until then an arm64 server gets `untested_pair`.
7. **Servers already on the containerd image store.** Recommendation: offer Go back there only once a row is tested with the `overlayfs` snapshotter. Today that store is on only for fresh installs of 29 and later, so this matters from the first move after 29.

## Alternatives considered

- **No Go back at all,** as ADR 0140 leaves it: a held server with a command. It's honest, and it's where every server outside a tested pair stays. But the person who wants to go back then runs a downgrade by hand with none of the checks above, on a server where the newer engine may have written what the older can't read.
- **Restore the server from a backup or a provider snapshot:** Dockwell doesn't hold whole-server images, a snapshot loses everything written since, and it restarts the whole machine. Where it exists it's a fine last resort, outside Dockwell.
- **Reinstall the earlier engine on an empty `/var/lib/docker` and pull again:** it reads nothing the newer engine wrote, so it always starts. But every container's writable layer, every volume Dockwell didn't back up, and every container outside Dockwell are lost, and every image is pulled again. It's the plan to use when a Go back can't be tested, and it should be a restore, not a Docker action.
- **An automatic Go back after a failed upgrade:** rejected in ADR 0140 and here. A downgrade on a server nobody is watching, over data nobody checked, is the way to lose it.
- **`dnf history undo` and `apt-get install --allow-downgrades` against the repository, without kept packages:** the distribution's `docker.io` versions leave the archive when a point release replaces them, and a repository can change what a version's file is. Kept files with checksums taken at the upgrade don't move.
- **A flag on `PlanDockerUpgrade` to pick an older version:** it would let any version go anywhere, without the receipt that says what the server ran before and what changed since. Go back's input is the receipt, so it's its own request.
- **Trusting Docker's compatibility without a tested list:** Docker and containerd make no downgrade promise, and containerd says formats may migrate between minors. Only a test of the exact pair says anything.

## Consequences

- A Docker upgrade can be undone, by a person, with a passkey, for 14 days, on servers where Dockwell has tested that exact pair. Everywhere else the server says why it can't, with one fix.
- Every upgrade keeps the earlier packages and two configuration files, at 150 to 250 MB a server for 14 days.
- For 14 days after an upgrade, Dockwell makes containers through the earlier engine's API.
- Go back uses the upgrade's runner, waves, gates and health checks, so a fix to one is a fix to both.
- A failed Go back holds the server with the commands for both directions, and Dockwell never tries again on its own.
- CI gains one real-Docker round trip per tested row, and a row can't land without its test.
- Going back across a containerd major takes more proof than a row within one.
