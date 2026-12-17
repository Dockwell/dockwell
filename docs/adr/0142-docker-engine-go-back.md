# 0142. A way back after a fleet Docker upgrade: a recovery kit first

- Status: Proposed
- Date: 2026-12-17
- Revised: 2026-12-17, after review round 1: no automated in-place Go back in these slices. What ships is a recovery kit (both package sets staged and authenticated, two tested offline commands, a read-only report of what going back would risk) and a CI harness that records what a round trip keeps, before any button.
- Revised: 2026-12-17, after review round 2:
  - recovery, and the upgrade itself, go through apt or dnf from a local repository made only of the verified kit;
  - the reviewed plan fingerprints the complete manifest of both sets;
  - full signature chains;
  - Dockwell's own volume generations;
  - a persisted inventory from before the upgrade, with "can't tell" where a fact is unknown;
  - an audited resolution for lost identities;
  - command conformance tests before any command is shown;
  - slice 0 investigations for what this record can't settle on paper.

## Context

[ADR 0140](0140-fleet-docker-upgrades-and-ssh-key-rotation.md) made Docker upgrades a fleet action and refused any downgrade. Its section 4 left one door open: "A manual Go back may come in a later slice, only for version pairs the project has tested as compatible. It would also need the storage driver and snapshotter verified unchanged, every package for the earlier version cached, and a recent backup of the affected volumes. Anything else says it can't go back."

The first draft of this record proposed that Go back. Review round 1 showed that Docker and containerd change and delete state as an engine starts, in ways no check before the restart catches. Round 2 showed that the narrower recovery kit still promised more than `dpkg` and `rpm` can do, and more than the agent's inventory can know. This revision keeps only what can be shown, says "can't tell" for the rest, and names the questions slice 0 must answer before slice 2 builds anything.

### What exists on main

- **The upgrade's receipt** lives in the agent's data folder, at `engine-upgrades/engine-<hash of the change ID>/receipt` (`internal/agent/docker_upgrade.go`). It holds the reviewed `HostDockerUpgrade`: the install kind and repository, `from` and `to`, the pinned transaction, the container record by Engine ID, the volume names, and the storage driver and snapshotter read before the install. An `active` marker keeps the server held across agent restarts.
- **The package rules** (`internal/agent/updates/docker.go`, `docker_dnf.go`):
  - apt pins each package as `name=version`, simulates the exact command twice, refuses any removal and any package outside the permitted set, and refuses a version that would go backwards. The install fetches from the configured repositories (`StartDockerUnit`).
  - dnf downloads the exact pins with `--downloadonly` at apply, then installs `--cacheonly`, with the unit's name as the transaction's comment. The dnf5 branch (`t3/1232-dnf5`, PR #1239) extends this to Fedora, and counts both `Upgrade` and `Replaced` entries when it reads history.
  - Nothing keeps the packages of the version that was replaced.
- **When the engine doesn't come back,** the step fails, the server stays held, and the step shows `DockerUpgradeProgress.recovery`:
  - on apt, `apt-get install --allow-downgrades docker-ce=… …` against the repository (`recoveryCommand`);
  - on dnf, `dnf history undo <id>` when the last history entry carries this unit's comment (`DockerRecovery`).

  Both depend on a repository that may have withdrawn the version since.
- **The runner drains before it dispatches `start`** (`internal/revision/docker_run.go`): it takes the server's replicas out of the ingress lists and runs the availability gate, then starts the install.
- **Holds and release:**
  - A held server's hold belongs to its upgrade change. Control admission (`checkEngineHolds`) and the agent's reservation (`reserveEngine`) refuse any second change on it.
  - When only apps' health fails, the runner releases the engine so a fixing deploy can run (ADR 0140's slice 1 amendment).
  - **Release hold** checks the receipt, an ended transaction, the engine's version, the driver and snapshotter, and every recorded container ID. It doesn't check images, volumes or packages beyond the pins.
- **The agent's RPC adapter** (`internal/control/agentapi/calls.go`) treats only `start`, `release` and `seal` as writes.
- **Docker settings' service-source reader** (`internal/resource/dockerdaemon/manager.go`) needs a live `dockerd` PID. It matches `/proc` against systemd's `ExecStart` and refuses unfamiliar flags. It doesn't read containerd.
- **Storage moves:** `docker.StorageMoves` lists aufs and devicemapper at 25 and overlay at 29. Docker's own record differs (below).
- **The Docker client** (`internal/docker`) already reads the daemon's `MinAPIVersion` and refuses an engine that no longer serves its API. `HostConfig` doesn't decode `AutoRemove`. Volume inventory reads the `com.docker.volume.anonymous` label.
- **Backups of volumes** ([ADR 0033](0033-backups-of-volumes-and-databases.md)). The manifest (`internal/backup/backup.go`) records:
  - the volume by name only;
  - `OneDatabase` for a dump of one database in a shared server;
  - `Changed`, the count of files that changed while they were read.

  So a backup can be partial, or of an earlier volume that had the same name.
- **Who reads what.** `GetChange` and `ListChanges` are open to a project's viewers, and a change passes `HostDockerUpgrade` through whole (`internal/control/testdata/roles.txt`, `changes.go`). `PlanDockerUpgrade` and `ManageDockerUpgrade` are install admin, session only.
- **Passkeys.** `ApplyChange` asks for `STEP_UP_ACTION_APPROVE_CHANGE` for a Docker upgrade, bound to `changeID:fingerprint`. That action "also stands for applying a change that gives something as much as root".
- **The CLI can't plan an upgrade.** No CLI credential may, so `dockwell servers upgrade-docker` hands its choices to the panel (`internal/cli/apicli/flow.go`).
- **Proto numbers.** ADR 0141's 770 to 775 are on main since #1237.

### What Docker, containerd and the package tools do

- **Docker 28.5.2 deletes containers set to remove themselves.** On start, `restore()` queues a container with `HostConfig.AutoRemove` for removal "if live-restore is disabled or if the container has already exited". It then calls `containerRm` with `ForceRemove: true, RemoveVolume: true` ([moby daemon.go at v28.5.2](https://github.com/moby/moby/blob/v28.5.2/daemon/daemon.go)). `removeMountPoints` then removes each volume mount whose `Spec.Source` is empty, so the container's anonymous volumes, and ignores one still in use by another container ([mounts.go](https://github.com/moby/moby/blob/v28.5.2/daemon/mounts.go#L48-L77)).
- **What a restart stops.** A Docker restart without live restore stops every container. containerd's own unit uses `KillMode=process` ([containerd.service at v2.1.5](https://github.com/containerd/containerd/blob/v2.1.5/containerd.service)), so replacing containerd alone leaves running shims, and with them tasks, in place.
- **Docker 29.1.3 rewrites every container's configuration as it starts.** `restore()` backfills the image platform, migrates restart policies and network modes, renames a fluentd option, and calls `checkpointAndSave` for every container, whatever client API made it ([moby daemon.go at docker-v29.1.3](https://github.com/moby/moby/blob/docker-v29.1.3/daemon/daemon.go#L336-L388), [container.go](https://github.com/moby/moby/blob/docker-v29.1.3/daemon/container/container.go#L193-L233)).
- **Docker 29.0 names a network feature that breaks on downgrade:** "If Docker is downgraded to a version that does not have this support the network will become unusable" (moby/moby#50114, [Engine 29 release notes](https://docs.docker.com/engine/release-notes/29/)). Network inspection reports the allocated subnet in place of what was requested ([network.go](https://github.com/moby/moby/blob/docker-v29.1.3/daemon/network.go#L809-L854)), so inspection alone can't tell a requested prefix size from an explicit subnet.
- **containerd 2.x migrates its metadata store.** The `v1` schema's version 4 migration, `migrateSandboxes`, "moves sandboxes from root bucket into v1 bucket", then deletes every non-`v1` namespace bucket at the root ([migrations.go at v2.1.5](https://github.com/containerd/containerd/blob/v2.1.5/core/metadata/migrations.go#L173-L252)). containerd 1.7 doesn't refuse a store at a newer schema version: `Init` skips migrations it already has and starts ([db.go at v1.7.28](https://github.com/containerd/containerd/blob/v1.7.28/metadata/db.go#L179-L197)). What 1.7 then reads correctly from a store 2.x migrated is not established.
- **containerd 1.7 refuses configuration version 3.** `ValidateV2` returns "unsupported config version" for any version above 2 ([config.go at v1.7.28](https://github.com/containerd/containerd/blob/v1.7.28/services/server/config/config.go)). containerd's `RELEASES.md` promises upgrades only, and lists storage and snapshot formats as not covered ([RELEASES.md](https://github.com/containerd/containerd/blob/main/RELEASES.md)).
- **`containerd config dump` loads plugins.** It tolerates a missing file and calls `LoadPlugins`, which can load host shared libraries ([config.go at v1.7.28](https://github.com/containerd/containerd/blob/v1.7.28/cmd/containerd/command/config.go#L47-L55), [server.go](https://github.com/containerd/containerd/blob/v1.7.28/services/server/server.go#L438-L448)).
- **An engine version doesn't fix its containerd.** `docker-ce` 5:29.1.3 for Debian 12 depends on `containerd.io (>= 1.7.27)`, and the bookworm index lists `containerd.io` 2.2.0 as revision `-2` (Docker's `Packages` index for bookworm, read on 2026-12-17).
- **The containerd image store** became "the default for fresh installs" in Engine 29.0, but not for daemons with `userns-remap`, and it could be turned on before 29. Turning it on hides the overlay2 store's images and containers, which "reappear if you switch back" ([containerd image store](https://docs.docker.com/engine/storage/containerd/)).
- **A volume's `CreatedAt` is not an identity.** On Linux, Moby reads it from the volume directory's ctime ([local_unix.go](https://github.com/moby/moby/blob/docker-v29.1.3/daemon/volume/local/local_unix.go#L229-L235)) and reports it in whole seconds ([convert.go](https://github.com/moby/moby/blob/docker-v29.1.3/daemon/volume/service/convert.go#L84-L91)). A `local` volume can also be backed by NFS or another mount through its options ([volumes](https://docs.docker.com/engine/storage/volumes/)).
- **`dpkg -i` isn't a transaction.** "At present dpkg does not do any dependency checking on downgrades and therefore will not warn you if the downgrade breaks the dependency of some other package." A package can stop `half-installed`, `unpacked` or `half-configured` ([dpkg](https://manpages.debian.org/bookworm/dpkg/dpkg.1.en.html)). `Replaces` can make another package's files disappear ([Debian policy 7.6](https://www.debian.org/doc/debian-policy/ch-relationships.html#overwriting-files-and-replacing-packages-replaces)).
- **`rpm -Uvh` can't finish a half-done upgrade.** `--oldpackage` allows an older version but not the same one, and an upgrade can erase packages through `Obsoletes` ([rpm](https://rpm.org/docs/4.20.x/man/rpm.8)).
- **Package authentication is a chain.** apt authenticates a repository's `InRelease`, whose checksums authenticate its indexes, whose checksums authenticate each package ([apt-secure](https://manpages.debian.org/bookworm/apt/apt-secure.8.en.html)). dnf checks metadata signatures only with `repo_gpgcheck`, and package signatures only with `gpgcheck`; both default to false, and the same `gpgkey` list serves both ([dnf configuration](https://github.com/rpm-software-management/dnf/blob/master/doc/conf_ref.rst)).
- **The API's minimum moved twice.** Engine 29.0 to 29.2 need API 1.44 or later, and 29.3 lowered it to 1.40 ([Engine 29 release notes](https://docs.docker.com/engine/release-notes/29/), [API version matrix](https://docs.docker.com/reference/api/engine/)).
- **Storage drivers were removed earlier than Dockwell's table says.** aufs and the legacy `overlay` driver were removed in 24.0, and devicemapper in 25.0 ([deprecated features](https://docs.docker.com/engine/deprecated/)).

So an engine that starts can delete containers and volumes, rewrite every container's configuration, and migrate containerd's store in ways no one has shown an earlier containerd reads. The low-level package tools can leave a server half installed. A volume's name and time don't say it's the same volume.

## Decision

### 1. No automated in-place Go back in these slices

- **Dockwell doesn't offer a Go back button, plan or step for Docker.** A plan's promise is that what it says happens is what happens. For going back, the evidence above shows Dockwell can't keep it.
- **What ships instead is a recovery kit,** which amends ADR 0140's upgrade and its failure path:
  - both complete package sets, authenticated through their full chains, in a local repository that the upgrade itself installs from (sections 2 and 3);
  - two offline recovery commands through apt or dnf from that repository, behind a check, each with its warning (section 4);
  - a persisted inventory from before the upgrade, and a read-only report of what going back would risk, which says "can't tell" where it can't (section 5);
  - stricter holds and release, and an audited resolution for lost identities (section 6).
- **Then a CI harness** that upgrades and goes back on exact package builds, and records what survives (section 9).
- **An automated Go back stays possible later,** under section 10's conditions, in a record of its own.

### 2. The reviewed manifest and its chain of trust

**The plan fingerprints the complete expected manifest of both sets before approval.** At planning, the agent reads, for every package the transaction changes or adds:

- the earlier set: the installed version;
- the target set: the reviewed pin.

For each, it records the file name, version, architecture, the origin (repository host and suite, or repository ID), the size, the SHA-256, and the full fingerprint of the key that signed it. This is the manifest, in `HostDockerUpgrade.kit`. The fingerprint covers it, so an approval is an approval of those bytes.

**Authentication is the full chain, or nothing:**

- **apt:**
  1. the repository's `InRelease` (or `Release` with `Release.gpg`) in apt's lists, verified with `gpgv` against the source's `signed-by` keyring, and the signer's full fingerprint read from `VALIDSIG`;
  2. the `Packages` index's SHA-256, listed in that `Release`;
  3. the package's SHA-256, listed in that `Packages`.
- **dnf:**
  1. `repomd.xml` verified against its detached signature, with a key from the repository's `gpgkey`, by full fingerprint;
  2. `primary.xml`'s checksum, listed in `repomd.xml`;
  3. the package's checksum, listed in `primary.xml`;
  4. the RPM's own signature (`rpm -K`), by a key with a full fingerprint from the same `gpgkey` list.

  Whether the repositories Dockwell supports sign `repomd.xml` at all is slice 0's question 2.

**Ambiguous or unprovable provenance refuses.** That covers a version listed by two origins, a signer outside the source's configured keys, a key known only by a short ID, and an installed version no longer listed in any signed index. In the last case Dockwell can't prove where the earlier set came from, so it can't keep a way back, and the server can't take a Dockwell upgrade: "Docker 28.5.2 on web-1 is no longer in any signed repository, so Dockwell can't keep a way back. Upgrade Docker on web-1 by hand." Open question 2 asks whether that's acceptable.

### 3. Staging, and the upgrade installing from the kit

**Staging comes first, before anything drains or stops.** The runner dispatches a new agent write, `stage`, before the drain and gate that precede `start`. The agent:

1. reserves space on every filesystem involved (below);
2. downloads each file of both sets with the package manager's own downloader (`apt-get download`, or `dnf download` in dnf4's plugin or dnf5's built-in command, as slice 0 checks), or takes it from the package cache;
3. checks each file's SHA-256, size and signer against the reviewed manifest. Any difference refuses with nothing drained: "A Docker package on web-1 doesn't match the reviewed plan. Nothing was stopped. Plan again.";
4. builds the local repository (below) in `kit.partial/`, fsyncs it, and renames it to `kit/`. Only a complete kit is ever named `kit`.

A kit that can't be staged refuses the step with nothing drained or stopped. The kit is required for every supported upgrade, with no bypass for space.

**The local repository is made only of the kit:**

- **apt:** a flat repository, `kit/repo/`, with a `Packages` file the agent writes from the files' control fields and digests, and a `Release` that lists its digest.
- **dnf, dnf4 and dnf5:** repository metadata over the same files, with `gpgcheck` on the packages and `repo_gpgcheck` on the metadata.
- **Signing:** the agent signs `Release` (as `InRelease`) or `repomd.xml` with a per-kit key, made at staging. It keeps the public half in `kit/key.asc` and destroys the private half once it has signed, so nothing else can ever be signed as this kit. The key's full fingerprint and the index's SHA-256 go into the receipt and to the control plane before any install. How the agent signs, and how it writes dnf's metadata, is slice 0's question 1, as it may need a library or a tool the agent build doesn't have.
- **Pinning:** apt reaches it with `signed-by=/…/kit/key.asc`. dnf reaches it with `--repofrompath` and the per-kit key as its `gpgkey`.

**The upgrade installs from the kit, not from the internet.** ADR 0140's transaction changes in one way: the reviewed pins are installed from the local repository, with every other source turned off:

- apt: `apt-get -o Dir::Etc::sourcelist=/…/kit/sources.list -o Dir::Etc::sourceparts=- -o Dir::State::Lists=/…/kit/lists -o Dir::Cache=/…/kit/cache -o Dir::Cache::Archives=/…/kit/archives/ install …`, with a fresh, empty `archives/` for every operation. apt 2.6 takes a file already in its archive cache by name and size without checking its digest again ([acquire-item.cc](https://github.com/Debian/apt/blob/2.6.1/apt-pkg/acquire-item.cc#L3492-L3505)), so the host's cache must never be in reach. A test puts a different build of the same name and size in the host cache and shows it isn't installed.
- apt's lists come from an authenticated `apt-get update` against the kit's final location, with the `signed-by` key readable by `_apt`, as part of staging.
- dnf: `dnf --disablerepo='*' --repofrompath=dockwell-kit-<id>,/…/kit/repo --enablerepo=dockwell-kit-<id> …`

**Immediately before the install,** inside `start`, the agent:

- reads the container inventory again, as ADR 0140 does;
- checks the kit's files against the manifest again;
- simulates the exact transaction against the local repository.

The simulation's complete set of installs, upgrades, downgrades, removals and erasures must equal the reviewed delta. Anything else refuses, with the install not begun.

apt's simulation can't see one thing: a package whose `Replaces` lets it take over another installed package's files, which dpkg then marks as disappeared without any planned removal ([policy 7.6.1](https://www.debian.org/doc/debian-policy/ch-relationships.html#overwriting-files-in-other-packages)). So the agent reads each kit package's `Replaces` and refuses when it names an installed package outside the delta. A fixture with `Replaces` alone, without `Conflicts` or `Breaks`, tests it. Since the repository holds only the reviewed files, no republication upstream can change what's installed between review and install.

**Space, per filesystem.** The agent sums what each distinct filesystem (by `st_dev`) will take, and reserves it with 5% of that disk left free, as ADR 0033 does:

- both sets and the repository on the data folder's filesystem;
- the unpacked files where the packages install;
- the package database (`/var/lib/dpkg` or `/var/lib/rpm`);
- any scratch folder.

The newest Debian 12 set from Docker's repository is about 102 MB for seven packages (with `docker-model-plugin`), and less without the optional plugins, so both sets come to about 200 MB on the data folder's disk. A shortfall refuses at planning, and again at staging, with the numbers: "Upgrading Docker on web-3 needs 280 MB free on /var to keep the way back, and has 120 MB."

**Retention.** The kit stays:

- through the upgrade, any hold, and its release or resolution;
- then 14 days after the later of the step's end and the release.

It is never removed while its receipt is active, held, unresolved or unreadable, or while a kit is still being staged. Cleanup is the agent's, and each removal is on the server's Activity.

### 4. Two offline recovery commands

**Both run apt or dnf from the kit's repository only,** so the package manager resolves dependencies, `Replaces`, `Obsoletes` and configuration files, and no other source can change what's installed. Neither is atomic. A package script can fail part way and leave packages unpacked or half configured. The commands make that visible and recoverable, not impossible.

**Each command is a check, then the transaction.** The first part is the agent build's own `dockwell kit check`, offline and read-only:

`dockwell kit check --receipt engine-3f9c… --direction back --index-sha256 6b1e…`

It refuses, changing nothing, unless all of these hold:

- the receipt is the server's current one, and its install unit has ended;
- the kit's signed index verifies with the kit's key, and its SHA-256 equals the one the control plane recorded from the reviewed plan, which the command carries;
- every file matches the manifest;
- the current installed state, read from `dpkg-query` or `rpm`, has been planned: each package of the chosen set is marked to install, upgrade, downgrade or reinstall at its pin;
- a simulation against the kit's repository changes exactly the kit's allowed delta for that direction, and erases or removes nothing outside it.

The second part is the transaction, generated from that plan:

- **apt,** for either direction:

  `apt-get -o Dir::Etc::sourcelist=/var/lib/dockwell/agent/engine-upgrades/engine-3f9c…/kit/sources.list -o Dir::Etc::sourceparts=- -o Dir::State::Lists=/var/lib/dockwell/agent/engine-upgrades/engine-3f9c…/kit/lists -o Dpkg::Options::=--force-confold --allow-downgrades --no-install-recommends --no-remove install docker-ce=5:28.5.2-1~debian.12~bookworm docker-ce-cli=5:28.5.2-1~debian.12~bookworm containerd.io=1.7.28-2~debian.12~bookworm …`

  A package already at its pin, or left `unpacked` or `half-configured`, is named with `--reinstall` so apt runs its scripts again.
- **dnf:** the same repository options, with `downgrade`, `upgrade` or `reinstall` per package as the plan says, in one `dnf shell` transaction (`dnf5 do` on dnf5), so they resolve together. The exact form is slice 0's question 3.

**Afterwards,** `dockwell kit check --after --direction back` reads every package's status and version, and passes only if each package of the chosen set is installed and fully configured (`install ok installed` in `dpkg-query`, or installed in `rpm -q` with no missing files in `rpm -V`) at its pin. It names any package left part way, with the one next command for it.

**Configuration files.** Both directions keep a file someone changed (`--force-confold`, or rpm's `.rpmnew`). What the earlier engine then reads is in the report (section 5). The kit's receipt keeps copies of `/etc/docker/daemon.json` and `/etc/containerd/config.toml` from before the upgrade, for a person to compare.

**When the back command isn't offered:**

- the kit isn't complete, or doesn't verify;
- the transaction is still active, or the receipt isn't the server's current one;
- the simulation would remove or erase a package outside the kit's delta, as reversing an upgrade that added a package might. The step says which: "Going back on web-1 would remove containerd-shim-runc, which Dockwell didn't install. Dockwell has no command back."

The forward command is offered while the kit verifies and the transaction has ended.

**The warning goes with the back command,** above it, wherever it's shown: "Going back may leave containers, networks or volumes unreadable, and may stop when a package script fails. On web-1, Dockwell found these at risk:", followed by the report's lines.

**Copies on the server.** The agent writes `kit/README` (0600, root) with the receipt's ID, the kit's index digest, the eligible commands only, their warnings and the report as text. It rewrites the file whenever the receipt's state changes, and removes it when the receipt stops being current. A stale README's commands fail their own check.

**A damaged kit is staged again under the same hold.** **Stage again** is a `ManageDockerUpgrade` action. It downloads the missing or damaged files, checks them against the reviewed manifest, and rebuilds the repository. It never releases or moves the hold. A file no longer downloadable leaves the kit incomplete, and the report says so.

**A kit that can't be repaired has its own resolution.** When **Stage again** can't complete the kit and the server otherwise passes every release check (one complete set installed and configured, its daemons running, every identity and before-value matching), the step offers **Release without a way back**: a passkey bound to the change, an audit event `docker_upgrade.kit_abandoned` naming the files that couldn't be had, and the receipt keeps the fact. A server that fails any other release check stays held.

**Nothing is shown until it's tested.** Slice 2 builds the commands and their conformance tests. Slice 3 shows them, once those tests pass (section 11).

### 5. The inventory and the report

**The inventory is persisted before the install,** in the receipt, fsynced, so a dead engine or a removed container can't erase the evidence. It holds what the agent can read, and marks what it can't as unknown:

| Fact | Source |
| --- | --- |
| Containers | ID, name, image, `AutoRemove`, restart policy, state, and every mount with its type, source, volume name and whether it's anonymous |
| Anonymous volumes | Name, the `com.docker.volume.anonymous` label, and every container that mounts it |
| Named volumes | Name, driver and driver options, mountpoint, the backing filesystem's device and mount source, and Dockwell's generation label where it has one |
| Networks | ID, driver, options and IPAM as inspected. For a network Dockwell made, also what it requested, from the agent's record. For any other network, the request is unknown |
| Images | ID and tags |
| User namespaces | Whether remapping is on, the remap user, its `/etc/subuid` and `/etc/subgid` ranges, and the remapped root folder |
| Roots and drivers | Docker's data root, containerd's root and state folders, storage driver, `driver-type`, snapshotter, cgroup driver |
| Running daemons | `dockerd`'s and `containerd`'s argv and executable, from `/proc/<pid>` |
| Service units | `docker.service` and `containerd.service` with every drop-in, read from the unit files (`systemctl cat`), and containerd's `imports` |
| Package membership | Every package of both sets, with its installed version and status |

**The report** is built from the inventory, the kit and the server as it is now. It shows on the held step and the server's Docker card while the kit is kept. It has one line per risk, and says "can't tell" wherever the inventory can't establish the fact. It offers no button that removes, switches or rewrites anything. Its only action is **Back up now**, for Dockwell's own volumes.

| Risk | Line, for example |
| --- | --- |
| A container set to remove itself | "report-job is set to remove itself. Docker deletes it, and its unnamed volumes no other container uses, when it starts without report-job running." |
| An anonymous volume | "An unnamed volume of report-job holds 1.2 GB. It goes if report-job is removed." Where the size can't be read: "Size: can't tell." |
| A network | For a network Dockwell made with a feature from the agent's table (starting with 29.0's moby/moby#50114): "Network shop_backend uses a subnet setting Docker 28.5 doesn't have, so it can't be used after going back." For any other network: "Network metrics: can't tell what was asked for, so can't tell whether Docker 28.5 can use it." |
| The containerd image store | "Docker on web-1 uses the containerd image store. An engine using overlay2 hides every image and container in it." |
| A containerd major change | "containerd moved from 1.7 to 2.2 on web-1. containerd 2 migrated its store, and whether containerd 1.7 reads it correctly can't be told." |
| `config.toml`'s version | A static parse of `version` and `imports`, with no binary run: "config.toml on web-1 is version 3, which containerd 1.7 refuses." A missing file reads as missing, never as passing. Anything else is "can't tell". |
| Every container's configuration rewritten | "Docker 29.1 rewrote every container's settings when it started. Whether Docker 28.5 reads them can't be told." |
| User namespaces, data root, cgroup driver | Each, before and now: "Docker on web-1 remaps users to dockremap (100000, 65536), as before." A fact the inventory lacks is "can't tell". |
| Daemon flags | The argv captured before, against the units now, with drop-ins: "A drop-in on web-1 now starts dockerd with --feature-x, which wasn't there before." Whether the earlier `dockerd` accepts a flag is "can't tell" until slice 0's question 4 settles it. |
| Backups | Per volume, by the rule below |
| No recorded round trip | "Dockwell has no record of going back from these exact Docker builds on Debian 12." |

The report's foot says: "Other changes the newer engine made may not show here."

**Backups count only for a volume's own generation, as a whole archive.**

- **Dockwell's volumes get a generation.** From slice 1, the agent makes every volume it creates with a label of its own, `dockwell.generation`, a random ID. Docker can't change a volume's labels after creation, so a volume made again under the same name has a new generation.
- **Identity is "same" only by that label,** with the backing device and mount source unchanged. A volume without the label, made by Dockwell before slice 1 or by anything else, has identity "unknown", never "same". So does a `local` volume backed by NFS or another network mount, whose contents can change outside the server.
- **Coverage.** A volume is covered only by a backup that is all of these:
  - a whole archive of the volume (`.tar.gz`) with no file that changed while it was read (`Changed` 0);
  - of the same generation, as the backup's manifest records it from slice 1;
  - present, hashing to its manifest's SHA-256, with no failed restore drill ([ADR 0068](0068-restore-drills.md)).
- **What the line says.** It gives the latest such backup and its age. A logical dump, whether of one database or all, is shown beside it, "Dump from 17 Dec, 02:00, not a copy of the volume", and never counts. A volume with identity "unknown" says: "pgdata: can't tell whether any backup is of this volume." **Back up now** opens ADR 0033's archive backup for a Dockwell volume, which, from slice 1, records the generation.

### 6. Holds, release and lost identities

- **The kit never releases or moves a hold.** It belongs to the upgrade's change and step, and makes no second change. `stage`, `start`, **Stage again** and the resolution below are writes in the agent adapter. The report is a read (`kit`), with the same capability and control-store checks as `plan`.
- **Integrity failures stay held, apart from app failures.** The runner releases a server whose engine and identities check out while apps fail, so a deploy can fix them, as today. A server stays held for any of:
  - an active transaction or an unreadable receipt;
  - an engine that doesn't answer;
  - package membership that matches neither set exactly;
  - running `dockerd` or `containerd` binaries other than the matched set's;
  - a changed data root, containerd root, storage driver, snapshotter, cgroup driver or user namespace mapping, compared with the persisted before-values;
  - a missing or replaced container, image or volume, or a volume whose generation changed;
  - a kit that no longer verifies.

  The step says which, apart from any app failure.
- **Release compares in either direction.** **Release hold** passes only when every package of one complete set, earlier or target, is installed and configured at its pin, with nothing of the other set left. The running daemons must be that set's, and every before-value and identity in the inventory must match, with these rules:
  - Docker's built-in networks (`bridge`, `host`, `none`) are compared by their effective configuration, not their ID, as Docker makes the default bridge anew on a cold start ([daemon_unix.go](https://github.com/moby/moby/blob/docker-v29.1.3/daemon/daemon_unix.go#L837-L882));
  - a user network that is gone is a lost identity, resolved by **Accept loss**;
  - a volume whose identity was already "unknown" before the upgrade is compared by name and backing mount only, and the release says so;
  - Docker packages outside the transaction must be at their before-versions.

  A mix of the two sets stays held.
- **A lost identity has its own resolution, never an ordinary release.** Some losses can't be undone: a container Docker removed for `AutoRemove` can't come back under its ID. While any recorded identity is gone, **Release hold** refuses, and the step offers **Accept loss**:
  - a reviewed resolution listing each lost container, image or volume, by server and ID, with its fingerprint;
  - an install admin applies it with `STEP_UP_ACTION_APPROVE_CHANGE`, bound to `changeID:resolution fingerprint`;
  - it's audited as `docker_upgrade.accept_loss`, with each object;
  - it releases the hold only if everything else checks out.
- **An unresolved hold never expires,** and neither does its kit.
- **ADR 0140's other rules stay:** `FleetDockerUpgrade`'s failover pause, the wave constraints, the control server last, and protected primaries left to their supervisor.

### 7. Data loss: every way, and what this record does

| Way data could be lost or made unreadable | What this record does |
| --- | --- |
| Docker deletes `AutoRemove` containers and their unshared anonymous volumes as it starts | The persisted inventory names each, with the volumes' references. The report and the back command's warning repeat them. A loss is resolved only by **Accept loss** |
| A newer engine rewrites every container's configuration | The report says so, and whether the earlier engine reads it is "can't tell" |
| A network uses a feature the earlier engine lacks | Named for networks Dockwell made. "Can't tell" for others |
| containerd migrates its store | The report names a containerd major change, and says whether 1.7 reads the result can't be told. The harness records what survives |
| containerd refuses its configuration | A static parse names version 3 against containerd 1.x. Anything else is "can't tell" |
| The image store switched | The report states the store before and now. Release holds on a change |
| Daemon flags the earlier engine refuses | Argv before, units and drop-ins now, compared and shown. Acceptance is "can't tell" until slice 0's question 4 |
| A user namespace, root or cgroup driver change | Before-values persisted. Release holds on a change |
| A volume's data lost with no copy | Coverage needs a whole archive of the same generation. Dumps never count, and an unknown identity says so |
| A volume made again under its name passes as the same | Generations, not names or times. Release holds on a changed generation |
| The return path vanishes upstream | Both sets staged before anything drains, and kept through any hold, its resolution, and 14 days |
| Wrong or tampered bytes are installed | Full signature chains to full fingerprints, a fingerprinted manifest, and installs only from the kit's signed local repository. Each command checks the index digest the control plane recorded |
| A transaction stops part way | apt or dnf with exact pins and the allowed delta. `--reinstall` for packages part way. The after-check names what's left. Release accepts only one complete, configured set |
| A downgrade removes or erases another package | The check simulates against the kit's repository and refuses any removal or erasure outside the delta |
| The kit is cleaned up while a server needs it | Cleanup skips staging, active, held, unresolved and unreadable receipts |
| A stale command runs after a later upgrade | Each command's check requires the current receipt and an ended transaction. The README is rewritten or removed with the receipt |
| The control plane's store stops mid-change | ADR 0140's store check on the control server, which goes last |

### 8. Who sees what

- **The report, the inventory and the commands are restricted.** They come only from `GetDockerUpgradeKit`, install admin, session only. They never appear in `GetChange`, `ListChanges`, change events, or the Docker overview, which accept tokens and other roles.
- **The manifest is part of the plan** (section 2), as the transaction already is: package names, versions, digests and signers, which a viewer of the change sees as they see its packages today. It holds no paths, argv, volumes or backups.
- **The commands take a passkey.** Showing them asks for `STEP_UP_ACTION_APPROVE_CHANGE`, bound to the upgrade change's `changeID:fingerprint`. The response then carries the commands, with the index digest built in. `DockerUpgradeProgress.recovery` stays empty for a step with a kit. Steps from before slice 2 keep showing it.
- **Tests** cover an admin token, a viewer, a developer and a project admin, a mismatched change and server, a proof for another change or fingerprint, and a stale proof, on every response path above.

### 9. The evidence harness

A CI round trip that records what survives. It's a measurement, not a gate on any feature.

- **Exact builds.** Each fixture names exact package versions with their digests, per distribution release and architecture. The test checks that what's installed matches. Debian 12, Ubuntu 24.04 and AlmaLinux 9 are separate fixtures. Fedora joins only with fixtures from real Fedora mirrors, after PR #1239.
- **Signed, on real storage.** The fixture repositories are signed with a test key that apt and dnf verify, with no `trusted=yes` and no `gpgcheck=0`. Engines run on overlay2 over a real filesystem, not `vfs`. A second profile uses the containerd image store with its `overlayfs` snapshotter.
- **Profiles:**
  - live restore on and off;
  - each storage profile;
  - each containerd pairing the fixture's engine accepts, so 1.7 and 2.x both run where `containerd.io (>= 1.7.27)` allows both.
- **Two kinds of fixture:**
  - **Recovery fixtures** hold only what a round trip is meant to keep, and must pass;
  - **Expected-loss fixtures** hold what's known to be lost, such as an `AutoRemove` container, and check that the report named it before and that **Accept loss** is the only way to release.
- **What runs, in each profile:**
  1. The setup:
     - containers through Dockwell's driver with its full option set;
     - named volumes with generations, files with checksums, and writable layers with checksums;
     - a network Dockwell made, one using the newest feature the fixture's engine has, and one made outside Dockwell;
     - a build that fills the cache, and images pulled.
  2. Upgrade through the agent, from the kit's local repository.
  3. Under the newer engine:
     - pull images and build again;
     - change a container's restart policy and attach it to a network;
     - carry traffic between containers.
  4. Cut the network, and run the kit's back command.
  5. Cold-restart the engine, and record, per object, whether it's kept, changed, lost or unreadable:
     - the engine's start;
     - every container by ID and its state;
     - every image, volume and network;
     - the files' checksums;
     - the build cache;
     - each container's restart.
  6. Run the forward command and record the same.
- **The record.** Each run writes `go-back-evidence.json`, per fixture and profile, as a CI artifact, with a summary on the job. CI compares the fixtures and profiles it expected against the subtests that passed, and fails the job if any skipped or is missing. The test is named `TestDockerKitRoundTripOnRealDocker`, so the Docker job runs it.
- **When it runs.** On main, and on a pull request that changes the upgrade, the kit, the fixtures or the harness, through a rule in `scripts/ci-jobs.sh` with its example in `scripts/ci-jobs-test.sh` (ADR 0050). amd64 only, starting with Docker's newest two minors.

### 10. Not now, and what would change that

**An in-place Go back button,** a plan that runs the back command with the upgrade's waves, gates and health checks, is not in these slices. A later record could propose it only for exact builds and profiles where all of these hold:

1. The harness's recovery fixtures have recorded round trips for those exact builds and that profile, with every object kept, across enough runs, with no flakes, for the evidence to stand on its own.
2. The containerd major doesn't change, and containerd isn't shared with anything else on the server.
3. A server with `AutoRemove` containers, anonymous volumes, networks of unknown request, or volumes of unknown identity is refused, not warned about.
4. A changed store, user namespace mapping, root or cgroup driver is refused.
5. The hold has a defined owner across both directions, with crash-safe hand-over.
6. Separate check and execute capabilities, with the check contract shipped first.
7. Whole, verified archives of the current generation of every volume, newer than the upgrade, required and enforced by the server.

### 11. Slices

Each slice ships alone and leaves nothing half done. The read-only contracts ship first. No command is shown before its conformance tests pass.

0. **Slice 0: investigations,** written into this record as an amendment before slice 2 starts. Each answers one open question below, with a prototype on Debian 12 and AlmaLinux 9 where it needs one.
1. **Slice 1: the inventory, the report and stricter release, read-only.**
   - What it does:
     - `AutoRemove` decoded;
     - the persisted inventory;
     - generation labels on every volume Dockwell makes, and in backup manifests;
     - the coverage rule;
     - release comparing before-values, identities and package membership;
     - integrity failures held apart from app failures;
     - **Accept loss**, with its audit action;
     - the report on the held step and the Docker card through `GetDockerUpgradeKit`, with the fields kept out of general responses;
     - `docker.StorageMoves` corrected to aufs and `overlay` at 24 and devicemapper at 25.
   - Capability: agent `Hello.docker_kit_report`.
   - Tests:
     - each report line from recorded `inspect`, `info`, unit and `/proc` fixtures, including "can't tell" for a network made outside Dockwell, a volume without a generation, an NFS-backed volume and a missing `config.toml`;
     - coverage refusing a dump, a copy with changed files, and an archive of another generation;
     - release holding on a mixed package set, a changed remap, a missing image and a re-made volume;
     - **Accept loss** as the only way past a removed `AutoRemove` container, on real Docker;
     - the access tests in section 8.
2. **Slice 2: staging, the local repository, the upgrade from the kit, and the commands' conformance tests, with no command shown.** Kit-based upgrades stay behind a flag that is off, so ADR 0140's existing recovery commands keep working, until slice 3 ships the commands and the README; slice 3 turns it on.
   - What it does:
     - the manifest at planning, with its full chains;
     - `stage` before the drain, with space per filesystem;
     - the per-kit key and the local repository;
     - ADR 0140's install switched to the kit's repository, with the final simulation against the delta;
     - retention and cleanup's protections, and **Stage again**;
     - `dockwell kit check` and the command generator.
   - Capability: agent `Hello.docker_kit_stage`, checked again at dispatch. Once this slice lands, an agent without it can't take a Dockwell upgrade, and the plan says so: "The agent on web-1 can't keep a way back. Upgrade the agent, then plan again." with **Upgrade agent**.
   - Tests, on real apt and dnf in systemd containers, in CI's Docker job, for both directions:
     - from the other set fully installed;
     - from the same set already installed;
     - from a transaction stopped after unpacking, and one whose `postinst` failed;
     - with a changed configuration file;
     - with a package `Replaces` or `Obsoletes` would remove, refused;
     - a repository withdrawn after staging;
     - a stale receipt and a running install refused by the check;
     - a reply lost at every receipt transition.
3. **Slice 3: the commands shown.** `GetDockerUpgradeKit` returns them behind the passkey. The panel gets **Show commands** with **Copy**. `kit/README` is written, `docker_upgrade.kit_shown` is audited, and `docs/fleet.md` gains the kit. Lands only when slice 2's conformance tests pass on every supported distribution.
   - e2e: `web/e2e/fleet-docker-kit-flow.ts` on the stand's fake package manager:
     1. see the plan's kit line;
     2. fail one server's engine, and read the report on the held step;
     3. show the commands with a passkey;
     4. **Release hold** after the fake forward command.

     Shots on desktop and phone.
4. **Slice 4: the evidence harness** (section 9).

### 12. Panel, API, audit and CLI

- **Panel:**
  - **The upgrade's plan** says per server that the kit is kept, its size, and its expiry rule.
  - **A held step** shows what failed, the report, **Show commands** (passkey), **Stage again** when the kit is damaged, **Accept loss** when an identity is gone, and **Release hold**.
  - **The server's Docker card,** while a kit is kept: "Docker 29.1.3 · upgraded 16 Dec · way back kept until 30 Dec", with **Show risks**.
  - Field text follows the text budget: one line of help per field, and each refusal a title and one sentence with its action.
- **API:**
  - One read RPC, `ChangeService.GetDockerUpgradeKit`, install admin, session only. It takes `change_id`, `server_id` and an optional `proof`, and returns the report, the kit's state and expiry, and, with a valid proof, the commands.
  - `ManageDockerUpgrade` gains the actions `stage_again` and `accept_loss`. The second carries the objects and the resolution's fingerprint.
- **Audit:**
  - `docker_upgrade.kit_shown` records each showing of the commands;
  - `docker_upgrade.accept_loss` records each lost object accepted;
  - **Stage again** and **Release hold** keep `docker_upgrade.manage`. **Release without a way back** is audited as `docker_upgrade.kit_abandoned`, behind the same passkey as **Accept loss**.

  Staging, size and removal are on the server's Activity.
- **CLI:** none for the kit. The CLI hands an upgrade to the panel today, and the kit follows it there. On the server, `dockwell kit check` and `kit/README` work offline.

### 13. Numbers, migration and capabilities

- **Proto block 780 to 789.** The highest block on main is 770 to 775 (ADR 0141, since #1237). Nothing on main or any branch uses 780 to 899 (checked on 2026-12-17 against main at `ef87de094` and every remote branch, and by the review across every pull request head). Fields added to messages that exist today take the block. New messages number from 1.
  - `change.proto`:
    - `HostDockerUpgrade.kit` 780 (`DockerKitManifest`: for each set, `KitPackage`s with file name, version, architecture, origin, size, SHA-256 and signer's full fingerprint);
    - `DockerUpgradeProgress.kit` 781 (`DockerKitState`: staged or not, the local index's SHA-256, the per-kit key's fingerprint, the expiry, and whether a back command exists, with no paths, argv or volumes);
    - `ManageDockerUpgradeRequest.accept_loss` 782 (`DockerLossAcceptance`: the objects and the resolution's fingerprint) and `ManageDockerUpgradeRequest.proof` 783.
  - New RPC `GetDockerUpgradeKit`, with its request and response numbered from 1. The report, inventory and commands live only there.
  - `docker.proto`: `DockerServerSummary.upgrade_kit` 780 (`DockerKitSummary`: the change, the expiry, and whether a hold is unresolved).
  - `agent.proto`:
    - `Hello.docker_kit_report` 780 and `Hello.docker_kit_stage` 781;
    - `UpgradeDocker.accept_loss` 782;
    - the operations `kit`, `stage`, `stage-again` and `accept-loss` on `UpgradeDocker.operation`, with no field.
  - 784 to 789 stay free.
- **No migration.** Kits, receipts and inventories live in the agent's data folder. The facts on the change live with its step. Generations are Docker volume labels and a field in the backup manifest's JSON. A slice that finds it needs a table takes the next number after main's.
- **The agent build** gains the inventory, report, staging, chain checks, local repository and `dockwell kit check`. It runs `gpgv`, `dpkg-query`, `rpm` and the package managers as tools. A signing library or a metadata writer, if slice 0 picks one, is listed in `cmd/dockwell/build_test.go` with what `make budgets` says it costs.

### Open questions

The owner's answers from round 2 are taken:

- a kit is required for every supported upgrade, with no bypass for space, and an agent without staging can't take a Dockwell upgrade once slice 2 lands;
- 14 days after the later of the step's end and the release, and never while a hold is unresolved;
- the harness on main and on pull requests that touch the upgrade, the kit or the fixtures, amd64, Debian 12, Ubuntu 24.04 and AlmaLinux 9, with command conformance tests first;
- an automated Go back only on a defensible evidence profile, never on time alone.

What remains, each with its slice 0 investigation:

1. **How the agent signs a kit and writes dnf's metadata** (round 2 finding 4, decision A). apt's `gpgv` verifies but can't sign, and `gnupg` isn't always installed. `createrepo_c` isn't installed on a typical server, and installing it would be a package outside the permitted set. Investigate: a Go OpenPGP library in the agent build, with its cost in `make budgets`, against the host's `gpg` where present; and writing `repomd.xml` and `primary.xml` in Go against dnf4's and dnf5's readers. Recommendation: Go for both, if the budget allows.
2. **Provenance where a repository doesn't sign its metadata, or no longer lists the installed version** (finding 4). Investigate whether Docker's RPM repositories and AlmaLinux's sign `repomd.xml`, and how often an installed Docker version is missing from every signed index on Debian and Ubuntu. Recommendation: refuse in both cases, as section 2 does, unless the numbers show that refuses most servers. Then ask again.
3. **The exact dnf transaction for mixed directions, and part-way states on both managers** (findings 1, 2 and 13). Investigate `dnf shell` and `dnf5 do` for one transaction that downgrades, upgrades and reinstalls together from a `--repofrompath` repository. Investigate `apt-get --reinstall` against `dpkg --configure -a` after a failed `postinst`, which could configure packages outside the delta. Recommendation: whichever passes slice 2's conformance tests without touching anything outside the delta. If neither manager can, the command for that case says so and stops.
4. **Checking the earlier `dockerd`'s flags and `daemon.json`** (finding 7). `dockerd --validate` would run a binary from the kit. Investigate whether it reads only the file, and whether a transient unit with no network, a read-only filesystem and no access to `/run` and Docker's data can run it safely. Recommendation: until shown, the report says "can't tell" for acceptance, as it does now.
5. **Identity of volumes made before slice 1** (finding 5). They have no generation, and Docker can't add one. Recommendation: keep "unknown", and let them gain a generation when Dockwell next makes them anew. Investigate whether the backing directory's device and inode, taken together, are a safe enough identity to offer as "probably the same", and say no if they aren't.

**Carried into the slices from the final review.** Each is a requirement on the slice that builds it, with a test:

- dnf: check each RPM's signature by the signer's full fingerprint, not `rpm -K` alone; keep every upstream package key offline in the kit; set the repository check options explicitly; test an absent vendor key and a rotated one.
- RPM scriptlet failures, `%post` included, are warnings to RPM: capture each scriptlet's result, and report "can't tell" where configuration can't be shown complete. `.rpmnew` and `.rpmsave` are both handled.
- The simulation and the install run under the package manager's lock, revalidated inside it, and an offline command holds the kit against release, **Stage again** and cleanup while it runs.
- Publishing a kit fsyncs every file and directory, renames, then fsyncs the parent, before staging is acknowledged. Replacing a damaged kit follows the same steps.
- The report's example lines say "may" where completion wasn't observed: a shared anonymous volume can survive, a migration can be skipped, and `systemctl cat` shows files on disk, not loaded units.
- The index digest is a staging receipt bound to the approved manifest. **Stage again** writes a new receipt and makes the old commands stale.

## Alternatives considered

- **The first draft's in-place Go back** (tested version pairs, kept earlier packages, preconditions, the upgrade's runner in reverse). Round 1 showed:
  - Docker deleting `AutoRemove` containers and their volumes as it starts;
  - Docker 29 rewriting every container's configuration;
  - containerd 2.x migrating its store;
  - a version pair not fixing containerd;
  - backups that could be partial or of another volume;
  - a held server the runner wouldn't admit a second change on.
- **Round 1's offline `dpkg -i` and `rpm -Uvh` commands:** `dpkg` doesn't check dependencies on a downgrade, and `Replaces` can take files from another package. `rpm` can't reinstall the same version with `--oldpackage`, and `Obsoletes` can erase packages. A package manager from a repository made only of the kit resolves all of that within an allowed delta.
- **Installing the upgrade from the internet and staging the kit beside it:** the bytes approved and the bytes installed could differ by a signed republication. Installing from the kit makes them the same files.
- **Trusting a volume's name and `CreatedAt`:** the time is a directory's ctime in whole seconds, and a volume made again in the same second passes. A label can be copied: Docker accepts any labels a caller sets when it makes a volume ([volume_routes.go](https://github.com/moby/moby/blob/v28.5.2/api/server/router/volume/volume_routes.go#L119-L125)), so the generation is only evidence alongside the backing device and mount source. Where a remake by something other than Dockwell can't be excluded, identity is "unknown".
- **No change at all,** as ADR 0140 leaves it: a held server with an `apt-get` or `dnf history undo` line that depends on the repository and says nothing of the risk.
- **Keeping only the earlier set:** then finishing an upgrade whose target version is withdrawn mid-hold is impossible.
- **Restore the server from a provider snapshot:** Dockwell doesn't hold whole-server images, and a snapshot loses everything written since. Where one exists it's a last resort, outside Dockwell.

## Consequences

- No Docker downgrade runs from Dockwell. A held server gets both package sets, a signed local repository made only of them, two checked offline commands through apt or dnf, and a report of what going back would risk that says "can't tell" where it can't.
- Every upgrade installs from its kit, so the bytes approved are the bytes installed.
- Every upgrade needs about 200 MB on the data folder's disk for its kit, kept until 14 days after it ends or its hold is resolved. A server without the room, an agent without staging, or a Docker version no signed repository still lists can't take a Dockwell upgrade.
- **Release hold** compares packages, daemons, roots, mappings and identities with what was there before. A lost identity needs **Accept loss**, with a passkey and an audit event.
- Dockwell's volumes gain a generation label, and a backup counts for going back only as a whole archive of that generation.
- Five questions go to slice 0 before slice 2 builds staging, and the commands are shown only once their conformance tests pass.
- CI gains command conformance tests on real apt and dnf, and a round-trip harness whose evidence a later record can use.
