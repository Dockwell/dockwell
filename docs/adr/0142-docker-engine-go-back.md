# 0142. A way back after a fleet Docker upgrade: a recovery kit first

- Status: Proposed
- Date: 2026-12-17
- Revised: 2026-12-17, after review round 1: no automated in-place Go back in these slices. What ships is a recovery kit (both package sets staged and authenticated, two tested offline commands, a read-only report of what going back would risk) and a CI harness that records what a round trip keeps, before any button.

## Context

[ADR 0140](0140-fleet-docker-upgrades-and-ssh-key-rotation.md) made Docker upgrades a fleet action and refused any downgrade. Its section 4 left one door open: "A manual Go back may come in a later slice, only for version pairs the project has tested as compatible. It would also need the storage driver and snapshotter verified unchanged, every package for the earlier version cached, and a recent backup of the affected volumes. Anything else says it can't go back."

The first draft of this record proposed that Go back: a tested list of version pairs, kept packages, 17 preconditions, and the upgrade's runner run in the other direction. The review showed that Docker and containerd themselves change and delete state when an engine starts, in ways no precondition Dockwell can check before the restart would catch. This revision decides what can be made safe now.

### What exists on main

- **The upgrade's receipt** lives in the agent's data folder, at `engine-upgrades/engine-<hash of the change ID>/receipt` (`internal/agent/docker_upgrade.go`). It holds the reviewed `HostDockerUpgrade`: the install kind and repository, `from` and `to`, the pinned transaction, the container record by Engine ID, the volume names, and the storage driver and snapshotter read before the install. An `active` marker keeps the server held across agent restarts.
- **The package rules** (`internal/agent/updates/docker.go`, `docker_dnf.go`):
  - apt pins each package as `name=version`, simulates the exact command twice, refuses any removal and any package outside the permitted set, and refuses a version that would go backwards.
  - dnf downloads the exact pins with `--downloadonly` at apply, then installs `--cacheonly`, with the unit's name as the transaction's comment. The dnf5 branch (`t3/1232-dnf5`, PR #1239) extends this to Fedora.
  - Nothing keeps the packages of the version that was replaced.
- **When the engine doesn't come back,** the step fails, the server stays held, and the step shows `DockerUpgradeProgress.recovery`:
  - on apt, `apt-get install --allow-downgrades docker-ce=… …` against the repository (`recoveryCommand`);
  - on dnf, `dnf history undo <id>` when the last history entry carries this unit's comment (`DockerRecovery`).

  Both depend on a repository that may have withdrawn the version since. dnf can't undo a transaction whose packages it can no longer fetch, and the dnf5 branch counts only `Upgrade` entries when it reads history ([docker_dnf.go at 0976e5b4f](https://github.com/Dockwell/dockwell/blob/0976e5b4faf867dd8b5269cf021f678cfa65116e/internal/agent/updates/docker_dnf.go#L425-L459)).
- **Holds and release** (`internal/revision/docker_run.go`, `internal/agent/unfinished.go`):
  - A held server's hold belongs to its upgrade change. Control admission (`checkEngineHolds`) and the agent's reservation (`reserveEngine`) refuse any second change on it.
  - When only apps' health fails, the runner releases the engine so a fixing deploy can run (ADR 0140's slice 1 amendment).
  - **Release hold** checks the receipt, an ended transaction, the engine's version, the driver and snapshotter, and every recorded container ID. It doesn't check images or volumes.
- **The agent's RPC adapter** (`internal/control/agentapi/calls.go`) treats only `start`, `release` and `seal` as writes.
- **Storage moves:** `docker.StorageMoves` lists aufs and devicemapper at 25 and overlay at 29. Docker's own record differs (below).
- **The Docker client** (`internal/docker`) negotiates at most API 1.47 for ordinary calls. It uses 1.48 and 1.49 for image archives, and mesh admission checks 1.50. `HostConfig` doesn't decode `AutoRemove`.
- **Backups of volumes** ([ADR 0033](0033-backups-of-volumes-and-databases.md)). The manifest (`internal/backup/backup.go`) records:
  - the volume by name only;
  - `OneDatabase` for a dump of one database in a shared server;
  - `Changed`, the count of files that changed while they were read.

  So a backup can be partial, or of an earlier volume that had the same name.
- **Passkeys.** `ApplyChange` asks for `STEP_UP_ACTION_APPROVE_CHANGE` for a Docker upgrade, bound to `changeID:fingerprint` ([ADR 0140's amendment](0140-fleet-docker-upgrades-and-ssh-key-rotation.md#amendment-for-root-changes) and #1236). That action "also stands for applying a change that gives something as much as root".
- **The CLI can't plan an upgrade.** No CLI credential may, so `dockwell servers upgrade-docker` hands its choices to the panel (`internal/cli/apicli/flow.go`).

### What Docker and containerd do when an engine starts

- **Docker 28.5.2 deletes containers set to remove themselves.** On start, `restore()` queues a container with `HostConfig.AutoRemove` for removal "if live-restore is disabled or if the container has already exited". It then calls `containerRm` with `ForceRemove: true, RemoveVolume: true`, which deletes the container's writable layer and its anonymous volumes ([moby daemon.go at v28.5.2](https://github.com/moby/moby/blob/v28.5.2/daemon/daemon.go)). Any engine restart, upgrade or downgrade, can trigger this. An engine change that also replaces containerd ends every task, so `--rm` containers go even with live restore on.
- **Docker 29.1.3 rewrites every container's configuration as it starts.** `restore()` backfills the image platform, migrates restart policies and network modes, renames a fluentd option, and then calls `checkpointAndSave` for every container, whatever client API made it ([moby daemon.go at docker-v29.1.3](https://github.com/moby/moby/blob/docker-v29.1.3/daemon/daemon.go#L336-L388), [container.go](https://github.com/moby/moby/blob/docker-v29.1.3/daemon/container/container.go#L193-L233)). An API ceiling on Dockwell's client can't prevent it.
- **Docker 29.0 names a network feature that breaks on downgrade:** "If Docker is downgraded to a version that does not have this support the network will become unusable" (moby/moby#50114, [Engine 29 release notes](https://docs.docker.com/engine/release-notes/29/)).
- **containerd 2.x migrates and deletes its old layout.** The `v1` schema's version 4 migration, `migrateSandboxes`, "moves sandboxes from root bucket into v1 bucket". It then deletes every non-`v1` namespace bucket at the root, whether or not it held sandboxes ([containerd migrations.go at v2.1.5](https://github.com/containerd/containerd/blob/v2.1.5/core/metadata/migrations.go#L173-L252)). containerd's `RELEASES.md` promises upgrades only: "Upgrades are supported for sequential minor releases", "There are no compatibility guarantees with upgrades to _major_ versions". It lists storage and snapshot formats as not covered: "we may migrate these formats" ([RELEASES.md](https://github.com/containerd/containerd/blob/main/RELEASES.md)).
- **An engine version doesn't fix its containerd.** `docker-ce` 29.1.3 for Debian 12 depends on `containerd.io (>= 1.7.27)` (Docker's `Packages` index for bookworm), so one engine release runs on containerd 1.7 or 2.x.
- **The containerd image store hides the other store's data.** It became "the default for fresh installs" in Engine 29.0, but not for daemons with `userns-remap`, and it could be turned on before 29. When it's on, "existing images and containers from the overlay2 driver remain on disk but become hidden", and they "reappear if you switch back" ([containerd image store](https://docs.docker.com/engine/storage/containerd/)).
- **Live restore holds across patch releases only** ([live restore](https://docs.docker.com/engine/daemon/live-restore/)).
- **An unknown key in `daemon.json`** fails `dockerd --validate` with "the following directives don't match any configuration option". A conflict between the file and the service's flags makes the daemon fail to start ([dockerd reference](https://docs.docker.com/reference/cli/dockerd/)). `--validate` shows the file parses. It doesn't show that the daemon starts.
- **The API's minimum moved twice.** Engine 29.0 to 29.2 need API 1.44 or later. 29.3 lowered it to 1.40 ([Engine 29 release notes](https://docs.docker.com/engine/release-notes/29/), [API version matrix](https://docs.docker.com/reference/api/engine/)). The daemon's own `/version` says its minimum.
- **Storage drivers were removed earlier than Dockwell's table says.** aufs and the legacy `overlay` driver were removed in 24.0, and devicemapper in 25.0 ([deprecated features](https://docs.docker.com/engine/deprecated/)).

So an engine that starts can delete containers and volumes, rewrite every container's configuration, and migrate containerd's store past what an earlier containerd reads. It does this before any check Dockwell runs after the restart, and none of it shows in the storage driver's name.

## Decision

### 1. No automated in-place Go back in these slices

- **Dockwell doesn't offer a Go back button, plan or step for Docker.** A plan's promise is that what it says happens is what happens. For going back, Dockwell can't keep that promise: the evidence above shows the engine and containerd deleting and rewriting state as they start, and no list of version numbers says which state a given server holds.
- **What ships instead is a recovery kit,** which amends ADR 0140's failure path:
  - both complete package sets, staged and authenticated before the upgrade stops anything (section 2);
  - two tested offline commands on a held step, forward and back, each with its warning (section 3);
  - a read-only report of what going back would risk, from the agent's own inventory (section 4);
  - stricter holds and release (section 5).
- **Then a CI harness** that upgrades and goes back on exact package builds, and records what survives (section 7). It produces evidence, not a feature.
- **An automated Go back stays possible later,** under the conditions in section 8, in a record of its own that cites the harness's evidence.

### 2. Both package sets, staged and authenticated

**At apply, before anything stops,** the agent stages two complete package sets in the receipt's folder, `kit/earlier/` and `kit/target/`:

- **earlier:** every package the transaction changes, at its installed version;
- **target:** the same packages at the reviewed pins, plus any package the transaction adds.

It does this after its last check of the plan and before the receipt says `installing`. If either set can't be staged and authenticated in full, the step refuses with nothing stopped or installed: "Dockwell couldn't keep Docker 28.5.2's packages on web-1, so nothing was installed. Check the repository, then plan again." The plan says beforehand that the kit is kept, with its size. The fingerprint covers that, so a staging failure can't quietly change what was reviewed (open question 1).

**Authentication, bound to the reviewed manifest.** Each package's entry in `kit/manifest.json` records:

- its name, version, architecture and size;
- the repository it came from, by host, suite or repository ID, and the index it was listed in;
- the key that signed that index or the package: on apt, the `InRelease` signer's fingerprint; on dnf, the RPM signature's key ID, among the repository's `gpgkey`s;
- its SHA-256, from the signed index (apt's `Packages`, dnf's `primary.xml`), and the file's own SHA-256, which must equal it.

A version listed by more than one origin, or by an origin other than the one apt or dnf installed from, is refused. So is a file whose digest or signature doesn't match. The manifest's own SHA-256 goes into the receipt and the step's progress before the install. The pins in the manifest must equal the reviewed transaction's `installed` and `available`, or the step refuses. Files are fetched by the package manager's own downloader (`apt-get download`, `dnf download`), into a root-owned folder, 0700, with files 0600. A package already gone from its repository can still come from `/var/cache/apt/archives` or dnf's cache, if its digest equals the signed index's entry. Nothing is staged on trust alone.

**Space, per filesystem.** The two sets take about 95 MB each for `docker-ce` with containerd and its plugins (the newest Debian 12 set in Docker's repository sums to 94 MB). Checking a set also unpacks the earlier `dockerd` and `containerd`, about as much again, in a scratch folder on the same filesystem. Before staging, the agent reserves the total on the filesystem holding its data folder, and leaves 5% of that disk free as ADR 0033 does. Without the room, the plan says so and can't be applied: "Upgrading Docker on web-3 needs 280 MB free on /var to keep the way back, and has 120 MB."

**Retention.** The kit stays:

- through the upgrade, any hold, and the release of that hold;
- for 14 days after the later of the step's end and the release.

Cleanup is the agent's, and checks first that no receipt using the kit is active or held, so it never removes a kit a server may still need. A later Docker upgrade on the server keeps its own kit, and the older kit goes once its own 14 days end. Each removal is on the server's Activity.

**What the upgrade installs doesn't change.** ADR 0140's transaction still installs the reviewed pins from the repository. The kit's target set comes from the same signed index, so its digests are those of what was installed, and slice 2 checks that after the install.

### 3. Two tested offline commands on a held step

When an upgrade step fails and the server stays held, the step shows two commands in place of today's single `recovery` line. Each has absolute paths to the kit's files and uses the low-level package tool, so no repository, mirror or network can change what it installs:

- **Forward,** to finish the upgrade:

  `dpkg --force-confold -i /var/lib/dockwell/agent/engine-upgrades/engine-3f9c…/kit/target/containerd.io_2.2.0-1~debian.12~bookworm_amd64.deb /var/lib/dockwell/agent/engine-upgrades/engine-3f9c…/kit/target/docker-ce_5%3a29.1.3-1~debian.12~bookworm_amd64.deb …`

  On dnf: `rpm -Uvh /var/lib/dockwell/…/kit/target/docker-ce-29.1.3-1.el9.x86_64.rpm …`
- **Back,** to reinstall the earlier packages:

  `dpkg --force-confold -i /var/lib/dockwell/…/kit/earlier/containerd.io_1.7.28-1~debian.12~bookworm_amd64.deb /var/lib/dockwell/…/kit/earlier/docker-ce_5%3a28.5.2-1~debian.12~bookworm_amd64.deb …`

  On dnf: `rpm -Uvh --oldpackage /var/lib/dockwell/…/kit/earlier/….rpm …`

Each command:

- names every file in its set, in one transaction, and nothing else;
- is preceded on the step by `sha256sum -c /var/lib/dockwell/…/kit/manifest.sha256`, which checks the files against the manifest;
- is generated by one function from the manifest, and exercised by the harness (section 7) on every fixture: forward after a failed start, back after an upgrade, both with the network cut.

**The back command carries its warning,** above it, and isn't shown without it: "Going back may leave containers, networks or volumes unreadable. On web-1, Dockwell found these at risk:", followed by the report's lines (section 4).

**When the back command isn't offered:**

- when the upgrade added a package, as a `docker.io` point release does when it splits one: reinstalling the earlier set leaves the new package in place, and Dockwell hasn't shown that's safe. The step says so: "Docker 20.10.24 added containerd-shim on web-1, so Dockwell has no command back."
- when the kit isn't complete or no longer matches its manifest.

The forward command is always offered while the kit is complete.

**Copies on the server.** The agent writes both commands, with the warning and the report as text, into `kit/README` (0600, root). They can be read on the server when the control plane is away, as when the control server's own Docker failed (ADR 0140 section 6).

**The server stays held.** Running either command is a person's act, outside Dockwell. **Release hold** then checks what's there (section 5).

### 4. What going back would risk: a read-only report

The agent builds the report from its own inventory. It shows on the held step, and on the server's Docker card for as long as the kit is kept. It has one line per risk, each naming the server and the object. It offers no button that removes, switches or rewrites anything. Its only action is **Back up now**, for Dockwell's own volumes.

| Risk | How the agent finds it | Line, for example |
| --- | --- | --- |
| A container set to remove itself | `HostConfig.AutoRemove`, which `internal/docker` will decode | "report-job is set to remove itself, so Docker deletes it and its anonymous volumes when it starts again." |
| An anonymous volume | A volume with no name given, mounted by one container | "An unnamed volume of report-job holds 1.2 GB and goes if report-job is removed." |
| A network using a newer-only feature | Each network's driver, IPAM and options, against a table in the agent build of features and the engine release that added them, starting with 29.0's moby/moby#50114 | "Network shop_backend uses a subnet setting Docker 28.5 doesn't have, so it can't be used after going back." |
| The containerd image store | `driver-type` `io.containerd.snapshotter.v1`, with the snapshotter's name, before and now | "Docker on web-1 uses the containerd image store. An engine using overlay2 hides every image and container in it." |
| A containerd major change | The earlier and target `containerd` versions in the kit | "containerd moved from 1.7 to 2.2 on web-1. containerd 2 migrates its store, and containerd 1.7 can't read it." |
| Every container's configuration rewritten | The target engine's major, from the table above | "Docker 29.1 rewrote every container's settings when it started. Dockwell hasn't shown that Docker 28.5 reads them." |
| User namespaces, data root and cgroup driver | `SecurityOptions` (`name=userns`), `DockerRootDir`, `CgroupDriver`, before and now | "Docker on web-1 keeps its data in /srv/docker and remaps users. Going back reads both as they are now." |
| Service flags and configuration | Dockwell's service-source checks (`internal/resource/dockerdaemon`): `dockerd`'s effective `ExecStart` with every systemd drop-in, `containerd --config`, and the files each reads | "A drop-in on web-1 starts dockerd with --feature-x, which Docker 28.5 doesn't accept." |
| `daemon.json` and `config.toml` | The earlier `dockerd --validate --config-file` and `containerd --config <file> config dump`, unpacked from the authenticated kit into a scratch folder and run as checks only, with no network and no access to Docker's data | "daemon.json parses for Docker 28.5. That doesn't show Docker 28.5 starts with it." |
| Backups | Each volume on the server, against the rule below | "pgdata on web-1 has no whole-volume backup since 16 Dec." with **Back up now** |
| No recorded round trip | The harness's evidence for these exact builds and profile (section 7) | "Dockwell has no record of going back from these exact Docker builds on Debian 12." |

**Backups count only as whole-volume coverage of the volume as it is now.** For each local volume, the report states the latest backup that is all of these:

- **whole:** an archive of the volume with no file that changed while it was read (`Changed` 0), or a known database's dump of every database (not `OneDatabase`);
- **of this volume:** its manifest records the volume's `CreatedAt`, slice 1's addition, and it equals the volume's now. A volume made again under the same name has no backup until a new one is taken;
- **verified:** the file is present and hashes to its manifest's SHA-256, and no restore drill of it has failed ([ADR 0068](0068-restore-drills.md)).

The line gives its age: "pgdata: whole backup from 16 Dec, 09:40, 2 days old." A partial dump, a copy with changed files, or a backup of an earlier volume of the same name is named as not covering it. **Back up now** opens ADR 0033's backup for a Dockwell volume. A volume Dockwell doesn't manage says "No backup in Dockwell", with nothing to click.

**What the report doesn't do.** It doesn't decide or block anything. It's what a person needs to judge the back command, gathered where they'll read it. Every risk Dockwell can find gets a line. Some risks have none, and the report says so at its foot: "Other changes the newer engine made may not show here."

### 5. Holds and release

- **The kit never releases or moves a hold.** It belongs to the upgrade's change and step, and makes no second change. Its staging is part of `start`, a write the agent adapter already treats as one. The report is a read (`kit`), with the same capability and control-store checks as `plan`.
- **Integrity failures stay held, apart from app failures.** The runner releases a server whose engine and identities check out while apps fail, so a deploy can fix them, as today. A server stays held for any of:
  - an active transaction or an unreadable receipt;
  - an engine that doesn't answer, or runs neither version of the kit;
  - a changed driver, snapshotter, data root or user namespace setting;
  - a missing or replaced container ID, image ID or volume;
  - a kit whose files no longer match its manifest while the hold stands.

  The step says which, apart from any app failure.
- **Release verification adds images and volumes.** Before the install, the receipt records every image ID and every volume's name and `CreatedAt` (`HostDockerUpgrade.identities`). **Release hold** checks that each is still there, beside the container IDs. A volume made again under its name fails the check.
- **After a person ran the back command,** **Release hold** accepts the earlier version only if every package of the earlier set is installed at its pin, as `dpkg-query` or `rpm -q` says. The same goes for the target set after the forward command. A mix of the two sets stays held.
- **ADR 0140's other rules stay:** `FleetDockerUpgrade`'s failover pause, the wave constraints, the control server last, and protected primaries left to their supervisor.

### 6. Data loss: every way, and what this record does

| Way data could be lost or made unreadable | What this record does |
| --- | --- |
| Docker deletes `AutoRemove` containers and their anonymous volumes as it starts | The report names each such container and anonymous volume. The back command's warning repeats them. Dockwell runs nothing |
| A newer engine rewrites every container's configuration | The report says so for the engine majors known to do it. No command back is presented as safe |
| A network uses a feature the earlier engine lacks | The report names it, from the agent's feature table |
| containerd migrates its store and deletes the old buckets | The report names a containerd major change. The harness records what survives for exact builds |
| The image store switched, hiding images and containers | The report states the store before and now |
| The earlier engine refuses its configuration or flags and doesn't start | The report runs the earlier binaries' own checks on the actual files, and reads the effective flags, saying a parse isn't a start |
| A user namespace, data root or cgroup driver change makes data appear missing | The report states each, before and now. Release holds on a change |
| A volume's data is lost with no copy | The report states each volume's whole, verified backup of the current volume, and offers **Back up now** for Dockwell's |
| The return path vanishes when a repository withdraws a version | Both sets are staged and authenticated before anything stops, and kept through any hold |
| Wrong or tampered bytes are installed | Only files whose digests and signers match the signed index, bound to the reviewed pins. Commands name absolute paths and use `dpkg` or `rpm`, with the manifest checked first |
| A partial transaction leaves the engine and containerd at different versions | Each command installs its whole set in one transaction. Release accepts only one complete set |
| The kit is cleaned up while a server still needs it | Cleanup skips any kit with an active or held receipt |
| A container, image or volume disappears without notice | The receipt records them all. Release holds on any that are gone or replaced |
| A split package is left behind on the way back | No back command is offered |
| The control plane's store stops mid-change | ADR 0140's store check on the control server, which goes last. The kit's README is readable on the server without the control plane |

### 7. The evidence harness

A CI round trip that records what survives. It's a measurement, not a gate on any feature.

- **Exact builds.** Each fixture names exact package versions with their digests, per distribution release and architecture, and the test checks that what's installed matches. Debian 12 and Ubuntu 24.04 are separate fixtures, as is AlmaLinux 9. Fedora joins only with fixtures from real Fedora mirrors, after PR #1239.
- **Signed, on real storage.** The fixture repositories are signed with a test key that apt and dnf verify (no `trusted=yes`, no `gpgcheck=0`). Engines run on overlay2 over a real filesystem, not `vfs`. A second profile uses the containerd image store with its `overlayfs` snapshotter.
- **Profiles:** live restore on and off, each storage profile, and each containerd pairing the fixture's engine accepts, so 1.7 and 2.x are both run where `containerd.io (>= 1.7.27)` allows both.
- **What runs, in each profile:**
  1. The setup:
     - containers through Dockwell's driver with its full option set;
     - a container with `AutoRemove`, and anonymous volumes;
     - named volumes with files whose checksums are taken, and writable layers with checksums too;
     - a custom network, and one using the newest feature the fixture's engine has;
     - a build that fills the cache, and images pulled.
  2. Upgrade through the agent, with the kit staged.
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
  7. Then the failure cases:
     - a repository withdrawn after staging;
     - an install whose package script fails part way;
     - a dnf history with no entry for the upgrade.
- **The record.** Each run writes `go-back-evidence.json`, per fixture and profile, as a CI artifact, and a summary on the job. CI compares the fixtures and profiles it expected against the subtests that passed, and fails the job if any skipped or is missing. The test is named `TestDockerKitRoundTripOnRealDocker`, so the Docker job runs it.
- **When it runs.** On main, and on a pull request that changes the upgrade, the kit, the fixtures or the harness, through a rule in `scripts/ci-jobs.sh` with its example in `scripts/ci-jobs-test.sh` (ADR 0050).

### 8. Not now, and what would change that

**An in-place Go back button,** a plan that reinstalls the earlier set with the upgrade's waves, gates and health checks, is not in these slices. A later record could propose it only for exact builds and profiles where all of these hold:

1. The harness has recorded round trips for those exact builds and that profile, with every object kept, over enough runs to trust it.
2. The containerd major doesn't change, and containerd isn't shared with anything else on the server.
3. A server with `AutoRemove` containers or anonymous volumes holding data is refused, not warned about.
4. A network with a newer-only feature, a changed store, or a changed user namespace, data root or cgroup driver is refused.
5. The hold has a defined owner across both directions: one change that owns the upgrade and its reversal, or a released source receipt before a second change, with crash-safe hand-over.
6. Separate check and execute capabilities, with the check contract shipped first.
7. Whole, verified backups of the current volumes, newer than the upgrade, required and enforced by the server.

Until then, the kit makes the manual way back honest about its risk and fast to run.

### 9. Permissions, audit, API, panel and CLI

- **Permissions:**
  - The report and the kit's facts (sizes, versions, manifest) are read-only, under the upgrade's own permissions: an install admin or the owner, in a signed-in session. No API token can read them, as no token can plan an upgrade.
  - **Showing the commands, or downloading the manifest,** takes the existing step-up for the upgrade: `STEP_UP_ACTION_APPROVE_CHANGE`, bound to the upgrade change's `changeID:fingerprint`. The proof is good for that change alone.
  - Staging the kit is part of applying the upgrade, which already takes that passkey and ADR 0064's typed confirmation.
- **Audit and Activity:**
  - A new audit action, `docker_upgrade.kit_shown`, records each showing of the commands, with the actor, change and server.
  - The kit's staging, its size and its removal are on the server's Activity.
  - **Release hold** keeps `docker_upgrade.manage`.
- **API:** no new plan RPC. One read RPC:
  - `ChangeService.GetDockerUpgradeKit`, session only, takes `change_id`, `server_id` and an optional `proof`;
  - it returns the report, the manifest's summary and the kit's expiry, and, with a valid proof, the two commands and the manifest.
  - `DockerUpgradeProgress.recovery` stays empty for a step with a kit, so the commands aren't readable without the step-up. Steps from before slice 2 keep showing it.
- **Panel:**
  - **A held step** shows what failed, the report's lines, and **Show commands**, which asks for the passkey, then shows the forward command and, with its warning, the back command, each with **Copy**.
  - **The server's Docker card,** while a kit is kept: "Docker 29.1.3 · upgraded 16 Dec · way back kept until 30 Dec", with **Show risks** for the report.
  - **The upgrade's plan** says per server that the kit is kept and its size, or why it can't be.
  - Field text follows the text budget: one line of help per field, and each refusal a title and one sentence with its action.
- **CLI:** none for the kit. The CLI hands an upgrade to the panel today, and the kit follows it there. On the server itself, `kit/README` holds the commands and the report.
- **Docs:** `docs/fleet.md`'s paragraph on going back gains the kit with slice 2. It keeps saying that Dockwell never goes back on its own.

### 10. Corrections to code on main

Slice 1 fixes what the review found wrong in today's code and claims:

- `docker.StorageMoves` follows Docker's deprecation record: aufs and `overlay` at 24, devicemapper at 25.
- The client reads the daemon's own `MinAPIVersion` from `/version` rather than assuming one. Dockwell's client keeps its own floor of 1.41.
- No API ceiling is added. The first draft's idea of creating containers through the earlier engine's API is dropped: it can't stop the engine's own rewrites, and it would have broken image archives (1.48 and 1.49) and mesh admission (1.50).

### 11. Numbers, migration and capabilities

- **Proto block 780 to 789.** The highest block on main is 760 to 769 (ADR 0140). ADR 0141 holds 770 to 779. Nothing on main or any open branch uses 780 to 899 (checked on 2026-12-17 at `2de6af29e`, and by the review across every remote branch and pull request head). Fields added to messages that exist today take the block. New messages number from 1. This narrower scope uses:
  - `change.proto`:
    - `HostDockerUpgrade.kit` 780 (`DockerUpgradeKit`: the manifest's SHA-256, its size and filesystem, the two sets as `KitPackage`s with name, version, architecture, origin, signer, SHA-256 and size, whether a back command exists and why not, and the expiry);
    - `HostDockerUpgrade.identities` 781 (`DockerIdentities`: image IDs, and volumes with their `CreatedAt`);
    - `DockerUpgradeProgress.risks` 782 (repeated `DockerKitRisk`: kind, object, line).
  - New RPC `GetDockerUpgradeKit`, with request and response messages numbered from 1. The commands live only in its response.
  - `docker.proto`: `DockerServerSummary.upgrade_kit` 780 (`DockerKitSummary`: the change, the expiry, and the count of risks).
  - `agent.proto`: `Hello.docker_kit` 780, the capability to stage a kit and report its risks. The report is an `UpgradeDocker` operation (`kit`), with no new field.
  - 783 to 789 stay free. A later Go back record may take them.
  - The first draft's `go_back`, `kept`, `from_api`, `go_back_until`, `return_command`, `PlanDockerGoBack`, `Hello.docker_go_back_pairs` and the new `ChangeSummaryKind` are dropped.
- **No migration.** Kits and receipts live in the agent's data folder, and the facts on the change live with its step. The backup manifest's new `volume_created` is a field in its JSON file. A slice that finds it needs a table takes the next number after main's.
- **The agent build** gains the staging, authentication and report code, and runs `dpkg-deb`, `rpm2cpio`, `gpgv` and `rpm -K` as tools, not linked. Nothing new is listed in `cmd/dockwell/build_test.go`. `make budgets` checks idle memory with each slice.
- **An agent without `docker_kit`** upgrades as ADR 0140 says, with today's recovery line, and its plan says: "The agent on web-1 can't keep a way back. Upgrade the agent first to keep one." with **Upgrade agent**.

### 12. Slices

Each slice ships alone and leaves nothing half done. The read-only contracts ship first.

1. **Slice 1: the report and stricter release, read-only.**
   - What it does:
     - `AutoRemove` decoded;
     - the receipt's identities, and **Release hold** checking images and volumes;
     - integrity failures held apart from app failures;
     - the backup manifest's `volume_created`, and the whole-coverage rule;
     - every report line that needs no kit, on the held step and the Docker card, through the `kit` operation;
     - the corrections in section 10.
   - Proto: `HostDockerUpgrade.identities` 781, `DockerUpgradeProgress.risks` 782, `DockerServerSummary.upgrade_kit` 780, agent `Hello.docker_kit` 780 (reporting only until slice 2).
   - Tests:
     - unit tests for each risk's detection from recorded `inspect` and `info` output, including a network with the 29.0 feature, the containerd store, userns and a drop-in flag;
     - backup coverage refusing a `OneDatabase` dump, a copy with `Changed` above 0, a backup of a volume made again, and a file whose digest doesn't match;
     - release holding on a missing image and a re-made volume;
     - `TestDockerUpgradeOnRealDocker` extended with an `AutoRemove` container that the report names.
2. **Slice 2: the kit.**
   - What it does:
     - staging and authenticating both sets, on apt and dnf;
     - space per filesystem, and retention that skips active receipts;
     - the two commands and the warning, `kit/README`;
     - `GetDockerUpgradeKit` with its step-up, `docker_upgrade.kit_shown`;
     - the panel's **Show commands**, card line and plan line, and docs;
     - the earlier binaries' configuration checks in the report.
   - Proto: `HostDockerUpgrade.kit` 780, the new RPC.
   - Tests:
     - recorded `apt-get download`, `Packages` and `InRelease` output, a version under two origins refused, a digest mismatch refused, a version gone from the repository found in apt's cache by digest;
     - staging that fails refusing the step with nothing stopped;
     - a kit kept through a hold and its release, and cleanup skipping it while held;
     - the step-up refusing a proof for another change or fingerprint;
     - no back command for a `docker.io` split.
   - e2e: `web/e2e/fleet-docker-kit-flow.ts` on the stand's fake package manager: see the plan's kit line, fail one server's engine, read the report on the held step, show the commands with a passkey, and **Release hold** after the fake forward command. Shots on desktop and phone.
3. **Slice 3: the evidence harness** (section 7), on Debian 12, Ubuntu 24.04 and AlmaLinux 9, with signed fixtures (`scripts/docker-upgrade-fixture.sh` and `scripts/docker-upgrade-dnf-fixture.sh` gain signing and exact digests), its `scripts/ci-jobs.sh` rule, and its artifact. Fedora fixtures follow PR #1239.

### Open questions

1. **A kit for every upgrade.** If staging fails, the upgrade refuses with nothing stopped. Recommendation: keep it required. A reviewed plan may go without a kit only by an explicit choice the fingerprint covers ("Upgrade without a way back"), for servers short of space.
2. **How long a kit stays.** Recommendation: 14 days after the later of the step's end and the hold's release, as a ceiling, about 190 MB a server for Docker's repository.
3. **Where the harness runs.** It's the slowest Docker job: one round trip per fixture, profile and containerd pairing. Recommendation: on main and on pull requests that touch the upgrade, the kit or the fixtures, amd64 only, starting with Docker's newest two minors on Debian 12, Ubuntu 24.04 and AlmaLinux 9.
4. **Whether to come back to an automated Go back** once the harness has data. Recommendation: decide from the evidence after a month of runs, in a new record, under section 8's conditions.

## Alternatives considered

- **The first draft's in-place Go back** (tested version pairs, kept earlier packages, preconditions, the upgrade's runner in reverse). The review showed:
  - Docker 28.5.2 deleting `AutoRemove` containers and their volumes as it starts;
  - Docker 29 rewriting every container's configuration whatever API made it;
  - containerd 2.x deleting its old layout;
  - a version pair not fixing containerd;
  - backups that could be partial or of another volume;
  - a return path that a repository could withdraw;
  - a held server that the runner wouldn't admit a second change on.

  Each could be patched in part, but together they leave a plan promising what it can't keep.
- **No change at all,** as ADR 0140 leaves it: a held server with an `apt-get` or `dnf history undo` line. It depends on the repository still having the version, says nothing of what going back risks, and on dnf can fail outright. The kit costs about 190 MB a server for 14 days and fixes all three.
- **Keeping only the earlier set:** then finishing an upgrade whose target version is withdrawn mid-hold is impossible. Both directions need their bytes.
- **Restore the server from a provider snapshot:** Dockwell doesn't hold whole-server images, and a snapshot loses everything written since. Where one exists it's a fine last resort, outside Dockwell.
- **Reinstall the earlier engine on an empty data root and pull again:** it always starts, but loses every writable layer, every volume without a backup, and everything outside Dockwell. It's a restore, not a Docker action.
- **An API ceiling during a window:** can't stop the engine's own rewrites at start, and breaks features Dockwell uses (section 10).

## Consequences

- No Docker downgrade runs from Dockwell. A held server gets both package sets, authenticated, with two offline commands that no repository can change, and a report of what going back would risk.
- Every upgrade keeps about 190 MB of packages per server, for up to 14 days after it ends or its hold is released. An upgrade with no room for them doesn't start, unless its plan says it goes without a way back.
- **Release hold** gets stricter: images and volumes join container IDs, and only one complete package set is accepted.
- Backups count for a volume only when they're whole, verified and of the volume as it is now. This is stricter than ADR 0033 needed until now.
- CI gains a round-trip harness that measures what survives going back, per exact build and profile. A later record can use its evidence, and nothing before then depends on it.
- Today's code is corrected: Docker's storage-driver removals, and the daemon's own API minimum.
