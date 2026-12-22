# Running on several servers

Dockwell runs one server or many from the same panel. With one server nothing on this page shows. When a second server joins, the panel offers each step below, and every one is a plan you review before it changes anything.

## Add a server

Open **Servers → Add server** and run the command it gives you on the new server. The new server needs no open ports: its agent dials out to the control server over mutual TLS. Labels such as `region:eu` or `pool:web` group servers for placement.

## Rename a server

Choose **Rename** in a server's row menu on **Servers**, or in its page's header menu, and give it a new name. Or run:

```sh
dockwell servers rename <server> --name <new name>
```

`<server>` is the server's ID or its current name. A name is lowercase letters, digits and hyphens, 1 to 63 characters, starting and ending with a letter or a digit, and no other server in the fleet has it. What you type is trimmed and made lowercase first.

A rename is not a plan, and nothing the server runs moves or restarts: a server is known by its ID everywhere. It goes on Activity with the name it replaced. Build settings keep a build server by its ID, so a rename can't send a build to the wrong server, and a setting saved by name before this is named by its ID as part of the rename. A script that names a server by its old name fails at its next call, with the names there are. Scripts that use IDs are untouched. [ADR 0128](adr/0128-renaming-a-server.md)

## Connect the servers privately

Servers reach each other's containers over a private WireGuard network ([ADR 0117](adr/0117-a-private-network-between-servers.md), [ADR 0127](adr/0127-paths-for-the-private-network.md)). It doesn't switch on by itself.

### What you do

Choose **Set up private network** on Servers. The plan shows which servers join, their private addresses, which apps change Docker networks on their next deploy, and the addresses Dockwell may test for each pair. An admin approves it once, with a passkey. That one review is all you do: it approves the members, their keys and the addresses that may be tested. It chooses no paths.

Each server's key stays on that server. Only public keys travel. Traffic is allowed only between the same environment's containers, and between environments only through a link you approve.

Servers need a system Docker Engine 28.2 or later with its iptables firewall backend, nftables, IPv4 forwarding and kernel WireGuard. Dockwell uses the legacy IPv4 raw and mangle tables where available. RHEL 9 and 10 and other servers without those tables can join when their kernel supports BPF netfilter links, netfilter hook dumps and BTF. The agent mounts bpffs at `/sys/fs/bpf` when needed. The plan gives a fix for each server that lacks a working guard. `dockwell servers mesh` shows the guard on each running mesh server. [ADR 0117](adr/0117-a-private-network-between-servers.md#independent-guards-on-kernels-without-legacy-tables-2026-12-04)

### How Dockwell picks a path

After the review, the agents test the approved addresses with signed UDP probes on the port WireGuard will use, UDP 51820, or UDP 51821 to a relay. A test counts only when the other server answers, so an address alone never proves a pair can talk.

For each pair, Dockwell takes the first of these that answers, in this order:

1. A public IPv4 address.
2. A public IPv6 address.
3. Tailscale, when both servers advertise an address on their `tailscale0` interface. Dockwell needs no Tailscale credential. Your tailnet's own rules still decide whether the other server may answer.
4. A relay: a public server in the fleet carries the pair's encrypted traffic without being able to read it ([ADR 0121](adr/0121-private-service-names-relay-and-key-rotation.md)). A server behind NAT reaches the others through one that has a public address this way.

When a path passes, Dockwell applies it on its own and records the old and new endpoints, with the test results, in Activity. Changing only the paths of servers already approved takes no second passkey. Membership, keys, the addresses that may be tested, an endpoint you set yourself, the relay choice, address ranges and links still take a reviewed plan. A pair checks its paths with no action from you while the tests run.

You can set an endpoint override for a server in the network's options. Setting or clearing one is a reviewed change. Dockwell keeps the current tunnel and offers the replacement in a later plan once it passes.

If no path passes for a pair, the card names the blocked peer, shows the test results, and offers the review that can fix it. A provider firewall or router still has to pass the same UDP destination it would pass for WireGuard.

### When a path stops working

Each pair keeps its own path. When a pair's path stops answering from both servers, Dockwell moves that pair on its own to the next approved path that passes. No other pair moves with it.

Before the move, the new path has to pass signed probes at the full packet size it will carry, in both directions, and then a live test of a few seconds on the pair's own tunnel. Each server undoes that test by itself if it doesn't pass. After the move, Dockwell confirms the path at full packet size. If that confirmation fails, it restores the path the pair had before. Activity records each move with the old and new endpoints and the test results.

Each pair sizes its packets for its own path: 1440 bytes on public IPv4, 1420 on public IPv6, 1220 on Tailscale and 1340 through a relay. A pair on Tailscale doesn't make the others use Tailscale's smaller size.

### Go back to a faster path

When a faster path passes its checks again, or another address of the relay could carry a relay group, Dockwell moves the pair back on its own once that path has passed full-size checks for 10 minutes. First it proves the path on a shadow tunnel: a second WireGuard tunnel, with keys of its own, in a network namespace only the agent holds, on the same outer addresses and ports. For 30 seconds each server sends one full-size echo a second through it, and needs 29 of the 30 answered, the last three included. The shadow is separate from the pair's working tunnel, and it closes after 37 seconds whatever happens. Then the pair moves, and both servers keep accepting the old path for 45 seconds. Dockwell confirms the new path at full packet size within 30 seconds, or goes back to the old one. A path whose echoes fail its proof waits 10 minutes before the next try, doubling up to a day. A proof that ends without a verdict, for example with no handshake, tries again after 2 minutes.

A pair moves on its own only when both servers have fixed endpoints that no other peer uses, and their agents are up to date. Otherwise its row offers **Switch to**, for example **Switch to Public IPv4**, and says why it waits for you. You review that move like any other path change, and Dockwell confirms it the same way.

A relay address move waits until every pair it affects has a passing check on the relay's current address, so that the pairs can go back to it if the move fails. If one pair fails during the move, the whole group goes back to the address it had.

A pair's row says how its current path came to be: returned to on its own, switched to after a review, confirmed at full packet size, or restored after a switch that didn't hold. `dockwell servers mesh` shows the same.

### What each state means

The Private network card on Servers shows one state per server. From three servers on, it folds to one line that counts servers by state, and keeps in sight any server with a fix of its own. `dockwell servers mesh` shows the same states, paths, last handshakes and test results.

- **Running**: the private network answers for this server, and its peers' tunnels check out.
- **No network report yet**: the server's agent hasn't reported on the private network yet. Wait for it to connect. If it stays, check the agent on that server.
- **Waiting for \<server\>**: this server waits on another server's agent, which has no current report. Bring that server back, then this one follows.
- **Checking paths**: the agents are testing the approved addresses for a pair. You do nothing. A path is applied on its own when a test passes.
- **Starting WireGuard**: the server is applying its private network policy. If it stays, check the agent's log on that server.
- **No path to \<server\>**: no tested way reaches that peer. The card shows the test results for the pair. Check the firewall or router that would have to pass UDP 51820 to the peer, or review an endpoint override.
- **Needs attention**: something about this server needs a look. The card says what it is and what to fix, with the fact first, then the consequence, then the fix. For example, an agent that needs an update to test paths, two servers with the same WireGuard key, or a reviewed path that stopped answering.
- **Not in the network yet**: the server isn't a member. Add it through **Set up private network** or the network's options, in a plan an admin approves with a passkey.

A failed test alone never marks a tunnel that still answers as down: a peer is reported running on its live handshake and inner checks, not on the outer test.

You need Docker Engine 28.2 or later and the WireGuard kernel module on each server.

## Upgrade Docker Engine

Select servers on **Servers**, choose **Run fleet action**, then **Upgrade Docker**. You can also pick servers by label. You need an install admin or owner session and a passkey. An API token cannot plan or apply this change.

Dockwell uses apt on Debian and Ubuntu, and dnf on AlmaLinux 9, Rocky Linux 9, RHEL 9 and Fedora. Alpine’s apk packages are unsupported. For Docker CE, the default stays within each server's current major. Choose a newer major or an exact release to change that. For `docker.io` and `moby-engine`, the distribution chooses the update. This action keeps the package source, storage driver, image store and live-restore setting as they are. A server that cannot take the upgrade is listed with the reason.

The CLI prints a link that fills in the fleet action and exits with status 4 (needs a person). Open the link in a signed-in panel session to review the target and request the plan. The CLI never sends a token for this action.

```sh
dockwell servers upgrade-docker --selector pool:web --version 27.5.1 --batch 2 --pause 30s
```

Use `--major 28` in place of `--version` to choose the newest available 28.x. The canary goes first unless you choose `--no-canary`. The control server always goes last, on its own, after every other server passes. If Dockwell cannot verify that its store will stay up, move the store off that server's Docker or upgrade the host by hand during maintenance.

**Move replicas first** is off by default. Dockwell offers it when the scheduler can place replicas on servers outside the upgrade. Each replacement must be healthy before the old replica comes off its server. Pinned services and services with local data stay in place. Check the plan for any other replicas that must stay. If no replica can move, select fewer servers or leave `--drain` off.

**Per pool** limits how many servers with the same `pool` label can restart together. It defaults to one. Use `--per-pool 2` to allow two per pool within the wave size. The plan explains which servers must wait. New reboot plans and updates that restart Docker without keeping containers running use the same limits and availability checks. Older reboot and update plans keep their reviewed waves.

### Review what stops

Open each server's inventory and package versions. Check single-instance apps, database writes and domains with only a local ingress. A proxy restart drops open connections, including uploads and WebSockets. To move writes before maintenance, review **Promote replica** separately and plan the upgrade again. Keep a way into the control server without its domain, for example `ssh -L 7600:127.0.0.1:7600 you@cp-1`. Open `localhost:7600` and sign in with a code, a recovery code or `dockwell recover`.

A patch can keep containers running when live-restore is already on and neither containerd nor runc changes. Otherwise, Dockwell restores managed containers by their original IDs. A paused container returns paused, a stopped one stays stopped, and a protected primary waits for its supervisor to verify its lease. Docker handles external containers according to their restart policies. Dockwell lists those left down.

Type the plan's confirmation code and confirm with your passkey. The waves separate replicas, database pairs and ingresses for the same fleet domain. Before each restart, another replica must be healthy and another ingress must serve each fleet domain. Dockwell waits up to two minutes for a peer to pass. If the change still waits, open the linked replicas or domain and choose **Check again** once another server can serve, or **Stop** and make a new plan. An incomplete drain stops the upgrade before the package manager runs.

### If a server fails

The plan lists checks that are already failing or unavailable, including tunnel-only routes that Dockwell cannot probe through the tunnel. Dockwell records which checks pass just before the upgrade. If a previously healthy app or route fails afterward, the rollout stops even with `--keep-going`. You can deploy a fix on that server.

Open the change in **Activity**. Check the named containers, service health and routes. Builds and other changes wait while the server is held. Even with `--keep-going`, a timeout or an unaccounted package transaction stops the rollout. A package install may still be running after 15 minutes. Check the unit and the apt or dnf log before intervening.

Dockwell never rolls Docker back automatically. A newer engine may have changed the data on disk. If the engine failed, review the journal and the manual recovery command on the step. On dnf hosts, the step shows `dnf history undo` with the transaction number only when the history entry matches this upgrade. Otherwise, inspect `dnf history list` to find the transaction. Check backups and storage compatibility before considering a downgrade. After repair, choose **Release hold**. Dockwell verifies the receipt, confirms the transaction ended, and checks the engine version, storage and recorded container IDs. A failed check keeps the hold. The engine must run either the requested version or the original version after manual recovery.

## Rotate an SSH key

On **Servers**, select servers, choose **Run fleet action**, then **Rotate an SSH key**. Choose one login account and check how many servers have it. A server without that account stays out. You need a signed-in install admin or owner session and a passkey to approve the exact plan, including an undo.

- **Replace** adds the new public key for up to 24 hours on each server with the old key. Turn on **Also add it where the old key isn't** only if you want to grant access on those other servers too. Replace needs OpenSSH 8.2 or later.
- **Add** grants access permanently without removing anything. Paste a single OpenSSH public key or choose its `.pub` file. Use Ed25519, ECDSA, a FIDO key or RSA with at least 2048 bits. Keep the private key on your device.
- **Remove** asks you to name an unrestricted key to keep. On a single server, **SSH → Keys** also lets you rely on an existing password-only sign-in route. Another unrestricted key must still remain.

Replace and Remove start with one server. Keep your existing session open and check the account, fingerprints and skipped servers in the plan. When a server waits for proof, copy the Dockwell command and run it on your computer. To use SSH directly, expand the server’s SSH command and enter your local key path before copying. Each login proves only that path to that server. A server without trustworthy sshd journal entries or where a key alone cannot sign in can only take Add through the fleet proof flow. Rotate externally managed keys at their source.

You can start from the CLI and open its link in the signed-in panel to review and approve the change.

```sh
dockwell servers rotate-ssh-key --selector pool:web --account deploy \
  --replace SHA256:OLD_FINGERPRINT --key ~/.ssh/deploy.pub --batch 2 --pause 30s
```

Use `--new` with a new filename to run your local `ssh-keygen`. After approval, enter the change ID when prompted or run `dockwell servers rotate-ssh-key --change ID --prove --key ~/.ssh/deploy.pub`. The CLI offers only that identity. Omit the file to use the matching key from your SSH agent. Use `--prove=false` to run the panel commands yourself. The command uses the reviewed IP address and displays the server name. Check the address before signing in, especially behind NAT.

If sshd reads keys from both default files, move any keys in `authorized_keys2` into `authorized_keys` before replacing or removing a key. The first line matching the key you keep must have no options. For Add and Replace, the agent checks the new key with sshd on IPv4 loopback.

**Skip** backs out one pending login. **Stop rotation** backs out pending keys and leaves committed servers alone. A pending replacement expires in sshd even while the agent is offline. If someone edited the file, check the warning under **SSH → Keys** and remove the expired line by hand. If the final check fails after commit, the account stays reserved. In **SSH → Keys**, select the account and check the login rules and key file. **Retry** repeats the final checks and finishes the removal if they pass. **Release** leaves the file unchanged and ends the reservation. Both actions require a passkey.

**Undo** checks that the file still matches the last write. To undo an Add, sign in with any remaining unrestricted key listed in the plan. Reversing a replacement restores the original lines, including their options, and requires another fresh login before the replacement comes off.

## Run an app on several servers

An app's **Placement** sets how many replicas it runs and where ([ADR 0118](adr/0118-a-small-scheduler-replicas-pools-cordon-and-drain.md)):

- A count, from 1 to 250, with at most one replica on each server.
- Any server, a pool such as `pool:web`, or any label selector such as `pool:web region:eu`. Dockwell says why it chose each server.
- A deploy rolls replicas one at a time, and a new one has to pass its health check before the next old one stops.
- An app with data volumes stays pinned to its server, and the plan says why.

**Cordon** a server to keep new replicas off it. **Drain** a server to move its replicas elsewhere, one at a time, before maintenance. Both can be undone.

## Build once, run on several servers

An app built from Git can run replicas on several servers ([ADR 0122](adr/0122-fleet-builders-and-image-distribution.md)):

- One server builds it. **Build server** on the app's Source panel picks one, or leave it on Automatic: the app's first server, or a server labelled `role:builder` that matches the replicas' architecture and can reach them.
- Only the build server gets Git access and build secrets. Each replica's server gets only its runtime settings.
- The other servers pull the image from the build server over the private network, checked by digest, with a ticket that works for that transfer alone. A failed or corrupted transfer stops before any replica changes.
- When the private network can't reach every server, set a private **Build registry** for the project and the image goes through it.
- An app on one server builds where it runs, as before.

## Move an app with data

In the app's **Replicas** panel, select **Move**, choose a destination server, and select **Review move**. The plan shows the volume sizes, disk space required on both servers and estimated downtime. Both servers must be reachable over the private network, and the app must be the only writer to its managed volumes.

Dockwell stages a copy while the app is running. It stops the source, copies and verifies the final data, then starts the destination. Traffic and private names follow the destination after it passes its health check. Dockwell retains the old volumes for seven days. **Move back** reviews a move in the other direction using the app's current data. [ADR 0124](adr/0124-moving-service-data-between-servers.md)

## Replace replicas after server loss

Automatic recovery is off by default. An install admin can review a service policy in the app's **Replicas** panel or a pool policy under **Server loss → Preview placements** on a server in that pool. Under **When a server is lost**, choose **Replace stateless replicas** and set how long to wait. The default wait is five minutes, with a minimum of two. The service policy can override the pool policy.

Dockwell replaces eligible replicas when a server has been away long enough and a destination fits. Stateful and pinned apps stay on their current servers. Recovery pauses when more than half the source pool is unreachable. Alerts show the replacement, capacity shortfall or pending cleanup. When a server returns, Dockwell removes its replaced copies before readmitting it to fleet ingress, Hetzner entries and private discovery.

Use **Rebalance** to review moving one replica to the scheduler's preferred server. Dockwell checks the new replica's health before removing the old copy.

## Serve one domain from every server

Once a second server is on the private network, a domain's row offers **Serve from every server** ([ADR 0120](adr/0120-fleet-ingress.md), [ADR 0129](adr/0129-fleet-upstream-identity-and-live-upstreams.md)):

- Every server that can serve the domain takes its traffic and sends each request to a healthy replica: one on the same server first, others over the private network.
- Each replica is reached by its own stable fleet address, not by the address Docker gave its container, so a Docker address reused by another container can never receive the replica's traffic. Caddy opens the app's own port at that address directly. No Dockwell process sits in the request path.
- Dockwell tells Caddy which replicas may serve by files Caddy checks as it goes, not by reloading its config. A replica, health or drain change takes effect without a reload, and existing visitor connections are not closed by a config change. Caddy keeps serving from those files while an agent is away, and after an agent restarts.
- Unhealthy replicas leave the list within seconds. Before a replica stops for a deploy, a drain or a scale-down, every server stops sending it new requests, the receiving server's kernel turns away new connections to it, and Dockwell waits until a live count shows no open sockets left for it. If that proof doesn't come by the deadline, the change fails and leaves the replica running, and the error says what to check or wait for.
- A replica whose database link has failed its check for 2 minutes is held out: every server that can reach another replica stops sending it new requests, and it's listed again on the first check that passes. A server that can't reach any other replica keeps sending to it, and when every replica's link fails, all of them keep serving. **Traffic path** and the app's page show the replica as "Held out · can't reach" its database, with the reason and the fix. See [Use a database on another server](#use-a-database-on-another-server).
- One certificate is issued for the domain and installed on every server.
- For a domain in a connected Cloudflare or Hetzner DNS zone, Dockwell keeps A and AAAA records for every server that can serve it, with a 60 s TTL. A failing server leaves the records within about 30 s, and the last record is never removed.
- Dockwell changes or removes only the records it created. Before it deletes or takes on a record at any provider, it checks the record is still exactly as Dockwell left it: its ID, value, proxy setting and comment. A record someone edited in the provider's dashboard is left alone and shown in **Traffic path** as changed outside Dockwell, where an install admin can review taking it over.
- After a control-plane restore, Dockwell makes no DNS change at any provider, and deletes no server at DigitalOcean or Vultr, until an install admin chooses **Resume provider work** in **Integrations** with a passkey, so a restored copy never undoes what happened since its backup. The card lists what waits, by kind, and **Servers** links a waiting deletion to it. A compromised server's address can still be removed.
- A fleet domain can also keep its records on your own DNS server, at deSEC, at DigitalOcean or at Route 53 ([ADR 0143](adr/0143-fleet-domains-at-any-dns-provider.md)). Connect it in **Integrations**:
  - **Your own DNS server** (BIND, Knot or PowerDNS), through RFC 2136 dynamic updates: choose **Connect RFC 2136** and enter the server's address and a TSIG key, then copy the update policy the sheet shows for your server.
  - **deSEC:** under **More DNS providers**, choose **Connect deSEC** and paste a token restricted by policies to writing A, AAAA and TXT records in its domains, with no token management. If deSEC won't list the token's domains, type them. deSEC keeps records for at least each domain's minimum TTL, often 3600 s, so a failing server can stay in some visitors' DNS that long. The plan and **Traffic path** say so.
  - **DigitalOcean:** under **More DNS providers**, choose **Connect DigitalOcean** and paste a custom token with `domain:read` and `domain:update` only. DigitalOcean can't limit a token to one domain.
  - **Route 53:** under **More DNS providers**, choose **Connect Route 53** and enter an IAM user's access key. **Copy IAM policy** gives a policy for the hosted zones you choose, limited to A, AAAA and TXT changes. If the key can't list hosted zones, enter their **Hosted zone IDs**. An account root key is refused, and Dockwell never reads AWS credentials from the environment or the instance metadata service.
  - Dockwell checks what the credential may change with a probe on a random name that can't touch your records.
  - A record already at the name, or one whose create Dockwell can't confirm, is left alone and shown in **Traffic path**, with **Check again**.
  - Dockwell paces its requests under each provider's limits and keeps a reserve for withdrawing failing servers and renewing certificates. When a share of deSEC's daily requests is spent, Traffic path says until when.
  - Moving a domain to or from one of these zones, **Release DNS management** and Hetzner entries aren't available for them yet.
- With no DNS provider connected for the domain, and if no provider ever published it, the plan serves it as **You keep the records**. You set the records at your DNS host, and Dockwell does the rest ([ADR 0143](adr/0143-fleet-domains-at-any-dns-provider.md), sections 5 and 6):
  - **Traffic path** shows the exact A and AAAA records to set, with **Copy records**, and checks them against public DNS: Not yet seen, Matches, Missing, Stale, Gone or Can't tell. An alert opens when a domain stays Gone, Stale or Missing for 30 minutes, and at once when it's Gone.
  - The certificate is proven over HTTP on port 80 by every server that DNS sends visitors to. Before Dockwell asks the certificate authority, each of those servers must answer. An address in DNS that isn't one of your servers holds the renewal, and Traffic path names it.
  - A server added to the domain says which address to add to DNS. A server that never had the domain's certificate key waits for it: an install admin chooses **Send \<server\> the certificate** with a passkey.
  - A server leaving the domain keeps serving until public DNS stops pointing at it, for as long as the record's TTL, or 48 hours when no TTL was seen. **Stop serving now** ends the wait. A server off the private network stops at once, and the plan says so first.
  - A wildcard domain needs a connected DNS provider, because its certificate can only be proven through DNS.
- **Traffic path** shows the records, the servers with their health and share of requests, and the replicas, including any replica still on the old way of reaching it and what stops it moving over.
- **Trace a request** ([ADR 0144](adr/0144-trace-a-request-computed-and-the-ingress-tab.md)), under Traffic path, from a domain's menu or from the Domains page: enter any URL of a domain you can read to see what public DNS answers, which servers it reaches and whether each serves the domain, the certificate, the route that answers, and the replicas behind it. The first step that fails is the result, with what to do. It sends no request to your app, and what Dockwell can't know is shown as unknown. Certificate names and addresses are shown only as far as your access goes. The same trace runs from the CLI with `dockwell domains trace --address <url>`.
- **The Ingress tab** on the Domains page, with two servers or more, lists every server that serves your fleet domains: whether it's serving all of them, some or none, or is leaving, its share of connections over the last 5 minutes, and the domains it serves. A server Dockwell hasn't heard from recently, or a domain not checked yet, reads as unknown, never as serving. Each row offers at most one action, such as **Copy records** for a leaving server whose address is still in your DNS; restarting, upgrading and sending a certificate are an install admin's. Shares and domains count only the domains you can read.
- **A server that joins later** isn't added to your fleet domains on its own ([ADR 0145](adr/0145-servers-that-join-fleet-ingress.md)). The Ingress tab offers it as "Not ingress" with **Add to N domains**, and the add-server sheet ends with the same offer; from the CLI, `dockwell domains add-ingress <server>`. The plan adds it to each domain in one reviewed change and changes nothing but the new server's own records. A domain it can't join yet is left out with the reason: one behind a Hetzner load balancer or floating IP, one moving between DNS providers, one it can't reach over the private network, or one whose DNS changes are paused after a restore. Where the new server needs a domain's certificate key for the first time, an install admin applies the plan; a developer can add it to the other domains alone. On a domain whose records you keep, the server waits for **Send the certificate** before it serves.
- If the control server goes away, every server keeps serving with what it had.

### When a server stops serving a domain

Dockwell refuses any change that would leave a fleet domain with no server shown to serve it, in each address family it serves now ([ADR 0147](adr/0147-a-serving-replacement-before-a-server-leaves.md)). That covers drains, removals, scheduler edits, a join's rollback, undo, provider moves, **Serve from one server**, a release and stopping an app. It checks when the plan is made and again as the change commits.

- **Shown to serve** means another server that stays passed two health checks of that family within 15 seconds, at its current address and for the domain's paths. It reaches a ready replica the change keeps, and, where Dockwell keeps the records, its record reads back live at every DNS provider and zone that publishes the domain. On a domain whose records you keep, its address must be in a fresh, clear answer from the domain's own nameservers, read again at commit; a resolver's cached answer never counts. An IPv4 check never counts for IPv6. Where the control server has no IPv6, another server of the fleet with a public IPv6 address checks over IPv6 instead, first the one that's leaving, and only while a change is being checked.
- **Anything Dockwell can't show refuses.** A provider it can't read, a record write still unanswered, or a check that's too old counts against the change.
- **Moving an app is a restart, not a departure.** A drain, a reboot or a recovery that takes an app's copy off one server and puts it on another keeps the same number of copies. The plan says "web restarts on web-2", and adds "web is unavailable until it starts there" when no other copy is shown serving.
- **Stop serving anyway.** A refused plan states the outage for each family, including how long visitors' DNS caches may still send them to the server. Applying it anyway asks you to type the first 8 characters of its fingerprint, and it's refused again if the outage has grown since you read it. From the CLI: `dockwell changes apply <change> --accept-fleet-outage <code>`.
- **Changes Dockwell makes on its own never accept an outage.** One that stays refused for 30 minutes raises the **Change waits for a serving server** alert, which opens Traffic path. Traffic path shows each server's proof per family, how long ago it was shown serving, and why it isn't.
- A compromised server still comes out at once.
- **On a domain whose records you keep,** a leaving server keeps serving while DNS points at it, as described above, and its automatic stop goes through the same check. It waits while DNS still sends visitors to the server, or for the record's TTL after DNS stops, or 48 hours when no TTL was seen. Traffic path then says it waits until another server is shown to serve the domain, and offers **Stop serving anyway**.
- **On a domain whose records Dockwell doesn't read,** nothing can be shown, so taking a server away always needs **Stop serving anyway**.
- Traffic path says "Answered HTTPS checks" for a server whose checks pass, and "Shown serving" only once DNS proof is complete too.

### Moving a live domain between DNS providers

You can move a live domain's DNS records between connected DNS providers (such as Cloudflare and Hetzner DNS, or separate Cloudflare accounts with different nameservers) without taking the domain offline, whether it's served from every server or from one ([ADR 0138](adr/0138-moving-a-live-fleet-domain-between-dns-providers.md)):

1. Open **Traffic path** for the domain and choose **Move to \<provider\>** (or **Move DNS provider** when several providers cover the zone). Dockwell keeps the current records live and writes the missing records at the new provider. The Start plan lists any matching records it can take on with an admin passkey. An admin can also review **Take over and replace** for conflicting records.
2. When **Traffic path** shows **Set these nameservers at your registrar**, copy the nameservers and update them there. If DNSSEC is active, remove the `DS` record at your registrar first. For a zone the old provider signs, or one whose signing Dockwell can't read, Traffic path waits out cached `DS` records first: the longest `DS` TTL seen, or 48 hours. When the record has cleared, Cloudflare users can review **Turn off DNSSEC** in Traffic path. Dockwell checks the parent referral, independent public resolvers, and every assigned nameserver at the new provider. An install admin can choose **Check again**.
3. **Traffic path** shows when the old delegation's caches can expire. The wait starts at the latest of the last source answer, the first agreed destination reading after it, and the first conclusive reading after any observation gap over two minutes. It uses the longest observed parent referral NS TTL and source NS/SOA TTL, with a 48-hour minimum if either is unreadable. Once **Ready to switch** appears, review **Finish move**. If cleanup stops partway after the route switches, choose **Finish move** again in Traffic path to review the remaining records. An admin uses a passkey to confirm any imported records Dockwell will keep managing, or to choose **Finish and release old records** when the source is unreachable.

If a move can't finish or cancel, an install admin can choose **Release DNS management**: Dockwell stops managing the domain's records and leaves them at both providers, and keeps renewing its HTTPS certificate through the provider public DNS points at. Traffic path then says which provider renews it, with **Renew through** when public DNS moves. Publishing the domain through a provider again takes its records back after a review.

**Cancel move** is available while delegation agrees on the current provider. After a switch or an observation gap over two minutes, Traffic path shows when cached delegation to the new provider can expire. If the new provider is unreachable, an admin can choose **Cancel and release new records** with a passkey once Cancel is available. Release leaves the provider's records in place and keeps a copy of replaced records for manual recovery through **Integrations**.

Three built-in alerts watch every move:

- **A DNS move stalls** opens when a move has waited on you, or on a failure, for a day. For example, the registrar still points at the old provider, DNSSEC must go first, the registrar names neither provider, the new provider lacks a record, or Finish is ready. A cache wait doesn't count, and neither does a check that can't read public DNS once.
- **A DNS provider stops answering during a move** opens as critical when no nameserver of a provider that public DNS may still send visitors to answers for the domain for 5 minutes. It also opens when the registrar names nameservers of neither provider that don't answer, and then offers the new provider's nameservers.
- **A DNS provider answers in part during a move** opens as a warning when one of its nameservers, or one server's address, is missing for 30 minutes. Traffic path shows which nameserver and address.

Each alert offers what resumes or cancels the move, such as **Copy nameservers**, **Finish move** or **Cancel move**, and opens Traffic path. [ADR 0138](adr/0138-moving-a-live-fleet-domain-between-dns-providers.md), section 8.

When two connected providers cover the same zone for a new route or unpublished fleet domain, Dockwell checks public delegation and picks the delegated provider automatically, asking only when delegation cannot tell. A domain served from one server moves its DNS provider the same way: choose **Traffic path** in its row's menu. When a domain published through Cloudflare's proxy moves to DNS-only records, the plan says it shows visitors the server's address and leaves the proxy, and an admin confirms each record with a passkey. A proxied domain that serves plain HTTP needs HTTPS on first. Changing a domain's provider directly, moving a domain with an active Hetzner entry, moving between zones with identical nameservers, or rotating a token to a different zone ID stays refused at plan time (`dns_provider_move_unsupported`) and points at Traffic path where a move can do it. Switching between two Cloudflare connections that hold the same Cloudflare zone ID stays within one scope and reassigns all records in place.

What changes on a server that takes part:

- The agent gives each fleet service a stable address from a reserved range, adds it inside the replica's network as a `/32`, and installs a host route and a neighbor entry for it, in a routing table of its own. Its nftables rules mark only traffic to those addresses from the reviewed WireGuard tunnels and from Caddy, and admit nothing else to them.
- An app that listens only on its Docker address has to listen on its fleet address too, or on every address. **Traffic path** says so for a replica that doesn't.
- New fleet routes need the direct addresses on both ends: the server that serves the domain and the server the replica runs on. An agent too old to offer them keeps the replica out of the new way, and **Traffic path** says to update it. Upgrade every participating agent before you rely on a fleet domain.
- A host with no cgroup v2 keeps the old way of reaching replicas. Nothing breaks, and **Traffic path** and the server's **Fleet traffic** card link to [how to enable cgroup v2](#enable-cgroup-v2) so the server can take the new way.

### When a replica can't use its fleet address

**Traffic path** and the **Fleet traffic** card on a server's page say what keeps a replica off its fleet address, with the fix beside it. A problem with the server itself, such as cgroup v1, is said once for the server, since it holds for every replica there. Until it's fixed, the replica keeps the old way and goes on serving.

#### Enable cgroup v2

Fleet addresses need the unified cgroup v2 hierarchy, which current releases of every supported distribution use by default. `stat -fc %T /sys/fs/cgroup` prints `cgroup2fs` on a server that has it. On one that doesn't:

- With systemd and GRUB, add `systemd.unified_cgroup_hierarchy=1` to `GRUB_CMDLINE_LINUX` in `/etc/default/grub`, run `update-grub` on Debian and Ubuntu or `grub2-mkconfig -o /boot/grub2/grub.cfg` on the RHEL family, and reboot.
- On Alpine with OpenRC, set `rc_cgroup_mode="unified"` in `/etc/rc.conf` and reboot.

As the agent connects again, it says it can take fleet addresses, and its replicas move over.

#### Run the agent in its own cgroup

The agent tells its own connections apart by its cgroup, so it needs one of its own. The installed service has one under systemd and OpenRC. An agent in a container sits at the root of its cgroup namespace and has none of its own, and so does one whose cgroup the server's cgroup hierarchy doesn't show. Run it as the installed service instead.

#### Let the kernel match fleet sockets

The agent's nftables rules match sockets by their cgroup v2 path, which needs Linux 5.13 or later with the `nft_socket` module, and the `nftables` package (nft 1.0 or later). Update the kernel or the package, or load the module with `modprobe nft_socket`, then restart the Dockwell service.

#### Give the agent its network privileges

The agent tries each fleet address setup in a scratch network namespace first, which needs root on the host with `CAP_NET_ADMIN` and `CAP_SYS_ADMIN`. Run the agent as the installed service, undo any unit change that drops those capabilities, and restart it.

#### Check the drain fence

Before a replica stops, the kernel on its server turns away new connections to it, and the agent reads that fence back. When it can't, the drain waits, and the change fails at its deadline with the replica still running. Check that nothing else on the server flushes the nftables ruleset, such as a firewall service that runs `nft flush ruleset` as it reloads, then retry the change.

#### Make the app answer on its fleet address

An app that listens only on its Docker address doesn't answer on its fleet address. Make it listen on every address, `0.0.0.0`, as most images do by default, and redeploy it. If it already does, check the private network between its server and the ingress servers, as [Connect the servers privately](#connect-the-servers-privately) says.

#### Move what conflicts with the fleet range

Each server gives its fleet addresses from a range of its own: the last `/26` of its container addresses on the private network, or `10.233.255.192/26` on a server without one. That range stays as long as the server is on the private network, so when a Docker network, a route or a policy rule on the server overlaps it, move what overlaps. Until then, the server's replicas are reached by their Docker addresses. **Traffic path** and the **Fleet traffic** card name the range and what conflicts with it, and for an admin they offer the fix:

- **A network Dockwell's private network addressed.** A bridge the private network gave a subnet before the range was reserved, such as an environment's `dockwell-mesh-…` bridge, can hold it. An admin's **Move network** opens the plan that moves it to a free subnet outside the range. It takes the containers on it off, makes it again with the same name, puts them back with the names they answer to, and restarts the running ones, which have new addresses there. Connections over the network drop while it moves, and the plan names the containers that restart. Applying it takes a passkey. The agent writes each step down first, so a move cut short, by a lost connection or a restart, is finished or put back as the agent carries on. An environment's own bridge that nothing uses goes instead, and Dockwell makes it again outside the range when an app needs it. A container that keeps restarting, or that keeps a fixed address, driver options, a gateway priority or links on the network, keeps the plan from being made, with its name and the fix.
- **A Docker network.** An admin's **Open network** shows what uses it, as `docker network inspect <name>` does on the server. Remove it if nothing does, or create it again with a subnet outside the range. For a Compose network, take its `ipam` subnet out of the file, or change it, and redeploy the stack.
- **A route.** `ip route show table all` lists it by its destination. Delete it with `ip route del <destination> table <table>`, which an admin's **Copy the command** gives, and take it out of what adds it, such as netplan, a VPN client or a startup script, so it doesn't come back.
- **A policy rule.** `ip rule show` lists it by its priority. Delete it with `ip rule del priority <priority>`, which an admin's **Copy the command** gives, and take it out of what adds it.
- **A route in the fleet routing table that Dockwell didn't add.** Dockwell's fleet routes are in table 24629. `ip route show table 24629` lists them; delete any other with `ip route del <destination> table 24629`, which an admin's **Copy the command** gives.

The agent checks again every few seconds, and once nothing conflicts, the server's replicas move to their fleet addresses.

#### Put the app on a bridge network

A replica's fleet address goes on a Docker bridge network it's on. One on no bridge, such as an app on a `macvlan`, `ipvlan` or overlay network alone, has nowhere for it, so it's reached by its Docker address. **Traffic path** names the networks it's on. An admin's **Open Compose file** opens its environment's Compose file, where its networks are set: give the service a bridge network, or take out its custom ones so it joins its environment's own bridge, and review the plan. Anyone else gets **Open app**.

## Call another app by name

Apps in the same environment reach each other at `<service>.<environment>.dockwell.internal`, such as `api.production.dockwell.internal`, wherever their replicas run. An app in another environment needs an approved link, and then uses the name with the project, `api.production.shop.dockwell.internal`. Names an environment can't see don't resolve. An app's **Variables** shows its name.

## Use a database on another server

An app on one server can use a database that Dockwell runs on another server in the fleet ([ADR 0134](adr/0134-an-apps-database-on-another-server.md)). Every engine Dockwell manages is supported: PostgreSQL, MySQL, MariaDB, standalone MongoDB, ClickHouse, Redis (6.2 or later) and Valkey. You pick it the same way as a database on the app's own server: through **Connect a database** on the app's page, or through **Use one you have** in the catalog install sheet, whether the database is in the app's own environment or another environment.

The sharing rules match single-server sharing: **Use one you have** offers databases installed from Dockwell's own catalog, and **Connect a database** offers databases Dockwell runs from an official image in a project you may change.

### How each engine shares across servers

- **PostgreSQL, MySQL and MariaDB.** Available through **Use one you have** and **Connect a database**. Each app gets its own user that reaches only its own database.
- **MongoDB.** Available through **Use one you have** and **Connect a database** as a standalone instance or an explicit `mongos` router with a `mongodb://` URL naming a host and port, with its own scoped user. Replica sets, `mongodb+srv://` URLs and unconfirmed topologies are refused across servers, each with a fix.
- **ClickHouse.** Available through **Use one you have** and **Connect a database** once administrator sign-in is verified. Each app gets its own user and database, and both ClickHouse ports (HTTP and native, 8123 and 9000 by default) are opened and checked from the app.
- **Redis and Valkey.** Available through **Use one you have** as a standalone Redis 6.2 or later or Valkey instance with a known port. Each app gets its own ACL user, held to its key and channel prefix and restored after a restart. Across environments, a cache link requires its own prefixed ACL user; the cache's administrator password never crosses environments. Through **Connect a database**, Redis and Valkey remain read links to replicas in their own environment.

### How the private path works

- **Private name and address.** The app connects to the database by its private name over the private network (`<service>.<environment>.dockwell.internal` in the same environment, or `<service>.<environment>.<project>.dockwell.internal` across environments), on the database's own port (or both ports for ClickHouse). Dockwell pins the database's address on its network without restarting it.
- **Narrow access across environments.** Within one environment, traffic already crosses the private network, and the reader's agent checks each port over the environment network too, for every engine. Across environments, Dockwell opens one TCP port path per port in one direction, from the app's containers that read the link to the database's pinned address and port. Other containers on the app's server cannot use the path or impersonate a reader, and the database end admits traffic only to the database's own container.
- **Encryption and clear-text passwords.** Traffic between servers travels inside WireGuard, with no extra database TLS layer; it is unencrypted only inside each of the two servers (on the server's bridge and the inner side of WireGuard). ClickHouse, Redis and Valkey send the app's password in clear text inside each server (over HTTP or native TCP for ClickHouse, and `AUTH` for Redis and Valkey). Every plan that puts or leaves a reader on another server from a ClickHouse, Redis or Valkey database states this clearly, and if a same-environment cache reader signs in as the default user, the plan names it as the cache's administrator password.
- **Reviewed plans and visibility.** Every plan that opens a path names it and says why. The **Private network** card on **Servers** lists every port path under **Database paths** with the project, environment, server, round trip and status, and the database's page lists **Apps on other servers** with each reader's server, round trip and problem action (**Open private network**, **Open**, or **Update the agent**). Turning external access off leaves private links working.
- **Start checks and alerts.** Before an app starts, its step waits up to 60 s for the path at both ends; once the app is healthy, the agent verifies the connection from inside the app for up to 30 s, rolling back if it fails. Afterwards the agent checks the link every 60 s. If the link fails for 2 minutes, a built-in alert opens naming the target app, its server and the problem, with the action that fixes it (**Start**, **Open logs**, **Redeploy**, **Update the agent** or **Open private network**). If the app serves a domain from every server, its replica is held out of traffic at the same moment, as [Serve one domain from every server](#serve-one-domain-from-every-server) says, and the alert says which servers still send to it.
- **Distance warnings.** The picker lists databases on the app's server first, then other servers nearest first, with the server name and round-trip time shown beside each option. From 10 ms on, Dockwell warns that each query waits that long and offers to move the app to the database's server or pick a database on the app's server instead. Distance warns and never refuses.
- **A new database for an app on several servers.** When you install an app that runs on several servers together with a new database, the database, its volume and its users go on one of them: the server with the most free memory, or the one you pick under **Advanced**, where the sheet asks where the database runs. The plan says why. The app's replicas on its other servers get the database's private name in the same plan, and each waits for its path before it starts. A replica on a server whose agent is too old to check the path starts without waiting, and the plan says so with **Upgrade agent**.

### Moves, drains, promotions and removals

- **Moving the app or database.** Scaling, draining, changing placement, lost-replica recovery and moving an app or database keep links working. When a change puts an app and its database on different servers for the first time, that same plan rewrites the link to the database's private name (covering each engine's URL format as well as PHP PDO DSNs such as `pgsql:host=…` and `mysql:host=…`). When they come back onto the same server, the app joins the local link network there. Moving a database whose link already uses its private name keeps that name so linked apps do not restart, and parting a link again re-pins the database and prepares the path.
- **Guarded moves.** A scale, drain, placement, recovery or move that would leave an app without a working path to its database is refused at plan time with an action. Moving a linked database to another environment while a reader runs on another server is also refused until the reader runs beside it. A placement, move or link edit that would send a Redis or Valkey cache's administrator password across environments is refused with an action to move the reader first.
- **Changes while a replica is held out.** A redeploy, drain, scale or move still runs while a replica is held out for its link, as long as every server that serves the domain keeps a replica it can reach. A change that would leave a server's ingress with only a replica it can't reach is refused, naming the servers and asking you to fix the private network between them first.
- **Moving a cache with its apps' users.** Moving a Redis or Valkey cache to another server takes its apps' managed ACL users with it, with the same names, passwords and key and channel prefixes. Each app switches to the new server only after its sign-in is checked there, and the users on the old server are removed after that. If a check fails, the move rolls back and the old server is left as it was. **Undo** copies the latest data back and restores the placement, the users and each app's link. The plan names the users that move, and warns that writes other clients make on the new server during the move are lost if it rolls back. Both servers' agents need v0.14.0 or later.
- **Promoting a read replica.** Promoting a read replica warns rather than refuses when a reader has no path to the promoted server, or when a promoted cache would leave a reader with an unsupported topology or version, an outdated agent, an unprefixed login or an administrator password crossing bridges, so you can still promote in an emergency.
- **Removing a server.** Removing a server that cuts cross-server links warns and names each link it cuts, requiring the plan's typed code and your passkey.
- **Marking an app's server compromised.** The removal plan sets new passwords for every cross-server database user that server held and ends their open sessions (`pg_terminate_backend` on PostgreSQL, `KILL` on MySQL and MariaDB, `CLIENT KILL USER` on Redis and Valkey, and open sessions on MongoDB). If a cache server's agent was downgraded and cannot end sessions, revocation still runs and the plan notes that existing sessions stay open. For an app whose password was set once at install, the plan notes that its old password still signs in and offers **Rotate anyway**.

### What is refused and why

The picker and plan check every server the app runs on against the database's server before applying. A database is greyed out with the reason and a fix when:

- **Servers are not on the private network, or have no working path.** Set up the private network, or open **Private network** to see why the pair cannot talk.
- **The database predates the private network.** Redeploy the database once so it moves onto a private-network bridge.
- **Custom or host networking.** The database or the app runs on custom networks the private network does not carry, or the app runs on the server's own network (`host`). Move the service onto its environment's network, or pick another database.
- **The database is unavailable.** The database is moving, stopped or failing its health check. Wait for the move, start it, or open it to check its logs.
- **Server disconnected or agent out of date.** A server whose agent cannot keep port paths, check same-environment ports, or end cache sessions when rotating passwords cannot take the link, and the option offers to update the agent on the server that blocks it.
- **MongoDB replica sets, SRV URLs or unconfirmed topology.** Replica sets, `mongodb+srv://` URLs and MongoDB instances whose topology has not been confirmed for the current revision cannot be linked across servers. Use a standalone MongoDB or `mongos` router with a `mongodb://` URL naming a host and port, or run the app beside its database.
- **ClickHouse without verified administrator sign-in.** Verify the database's administrator sign-in before sharing it from the install sheet.
- **Unsupported Redis or Valkey setups.** Redis Cluster, Sentinel, command wrappers, custom config files, Redis older than 6.2, unconfirmed floating image tags and apps that do not set a key prefix cannot share a cache across servers. Run the app beside the cache, upgrade to Redis 6.2 or later, or pick a standalone Redis or Valkey instance with a known port.

## Database replicas

PostgreSQL, MySQL, MariaDB, Redis and Valkey databases can have a read replica on another server over the private network ([ADR 0119](adr/0119-postgresql-read-replicas.md), [ADR 0123](adr/0123-sql-and-key-value-read-replicas.md)):

- **Add a replica** in the database's **Replicas** section. The plan shows the first copy and how much of the primary's disk replication may use. On MySQL, MariaDB, Redis and Valkey the first replica restarts the primary once, and the plan says what apps see.
- A Redis or Valkey primary that doesn't save to disk is refused, with an action that turns on append-only persistence first.
- The page shows each replica's lag, and an alert says when one falls behind.
- An app can connect to a replica for reads only. On Redis and Valkey its read-only user sees only that app's keys when apps on the cache keep to their own.
- **Promote replica** makes a replica the primary, with a passkey. Dockwell stops writes on the old primary first when it can reach it, and keeps it from starting writable again until you rebuild it. Redis and Valkey replicate asynchronously, so their plan says which recent writes can be lost.
- Dockwell never promotes a replica by itself unless you turn on automatic failover.

Replicas follow the primary, mistakes included. Keep backups to recover earlier data.

### Automatic failover

PostgreSQL, MySQL 8.0.29+, MariaDB 12.3+, Redis 6.2+ and Valkey can fail over on their own with one streaming replica ([ADR 0137](adr/0137-automatic-database-failover.md)):

- Upgrade the control server before the agents so it can recognize a fenced primary. Older control servers see a stopped or unavailable database and keep the replica in place. Until its agent is updated, a Docker error can make an existing fence marker look confirmed while the primary is still running.
- **Turn on automatic failover** in the database's **Replicas** section, or run `dockwell databases failover <db> --enabled [--mode async|sync]`. It's off by default, and turning it on is a reviewed plan with a passkey.
- **Asynchronous SQL:** PostgreSQL, MySQL and MariaDB use a 30 s lag limit by default. Set it to 5 s to 15 min under **Advanced** or with `--max-lag-seconds`. The completion alert reports how much time elapsed from the latest reliably dated primary sample the standby received through the old primary's latest possible lease expiry. If Dockwell cannot date that sample, the alert says the loss window is unknown. The old primary can still take writes after losing replication, until its 30 s write lease expires. PostgreSQL compares flushed and received WAL positions. MySQL and MariaDB compare committed GTIDs with transactions already received. Dockwell retries while a worker is applying a transaction or the standby keeps committing received transactions. A drain still running after three minutes opens an alert. If the SQL applier fails or stalls while idle, the database page and failover alert describe the problem. Fix the applier and resume the change. The standby must apply every received transaction before it can take writes.
- **Redis and Valkey:** The primary needs append-only persistence and a pinned private address. Use **Turn on persistence** in **Replicas** if persistence is off. The default lag limit is 4 MiB. Set it to 1 to 16 MiB under **Advanced** or pass bytes with `--max-lag-bytes`. The limit also fits within the replication backlog. If bytes were outstanding, the last acknowledgment must have arrived within 10 s at the last sample. The byte limit applies to the sample. Writes that do not reach the replica before the lease expires can be lost. The completion alert reports a loss window when the replica confirms it received a reliably dated primary offset on the same stream. Both automatic and manual promotion use the current Dockwell-managed ACL users, including read-only link users. Revoked credentials stay revoked.
- **Synchronous PostgreSQL:** Choosing **Synchronous** (`--mode sync`) sets `synchronous_standby_names` and `synchronous_commit = on` live on PostgreSQL without a restart so every commit at `synchronous_commit = on` flushes to the standby before returning. Once PostgreSQL itself confirms the standby is synchronous (`sync_state = 'sync'`) and caught up past the mode switch, automatic failover loses zero committed writes and skips the async lag bound; before confirmation, async lag rules still apply. If the primary and standby are 10 ms or more apart, the arming plan warns that every commit waits one round trip, and any per-database or per-role `synchronous_commit` override (`off`, `local`, `remote_write`) is flagged in the plan. Note PostgreSQL's own limits: sessions, roles, or databases with `synchronous_commit` set to `off` or `local`, or clients that cancel a synchronous wait (such as `statement_timeout` during a stall), do not wait for the standby, and locally committed unacknowledged rows can be visible to other sessions on the primary during a stall. Switching from synchronous to asynchronous requires a passkey; switching from asynchronous to synchronous is an ordinary plan.
- **When a synchronous standby disconnects:** Writes on the primary wait rather than silently dropping the zero-loss guarantee. Dockwell decides a stall from the primary's own view of `pg_stat_replication` (standby absent, not streaming, or not `sync`), so normal synchronous commit waits on a busy database or losing only the standby agent's control link never raise a false alert. After 30 s while the primary is healthy, Dockwell raises a critical alert, refuses Dockwell-managed PostgreSQL user, logical-database, and password changes on that database (at both proposal and apply time) until resolved, and puts **Resume writes without standby** one click away in the alert and on the database page (a reviewed plan that clears `synchronous_standby_names` and turns failover off so writes flow again at once). Planned reboots, updates, and agent upgrades on the standby's server carry a plan note warning that primary writes wait until the standby is back, and hold the stall alert during the change plus a 60 s grace window; a cordoned primary never hides a real stall. Disarming, removing the standby, promoting, rebuilding, or restoring a control-plane backup from before synchronous mode also clears any live Dockwell `synchronous_standby_names` setting (and records a pending clear if PostgreSQL was stopped at the time) so a primary never waits on a standby that is gone.
- It needs three different servers: the control server, the primary's server and the replica's server. The primary and the replica must reach each other directly over the private network, not through the control server. The panel says what's missing, with an action to fix it.
- Dockwell promotes the replica only when both the control server and the replica have lost the primary for the wait window (45 s by default), and in asynchronous mode only when the replica's last lag was within the engine's bound. A planned reboot or upgrade, a cordon or drain, a control-server restart or one broken link never starts it.
- **Cancel failover** stops a countdown in progress.
- If the control server restarts during the countdown, Dockwell can still fail over after the startup hold using replication evidence it saved before the restart, as long as the control server itself did not reboot. The standby must confirm its position and the old primary must be fenced. If Dockwell cannot establish the write-loss bound from that evidence, a critical alert offers **Promote replica** for a reviewed manual promotion.
- The primary takes writes only while it holds a 30 s lease, which it renews with the control server or the replica. A primary that loses both stops taking writes before the replica is promoted. So a server that was only cut off never comes back as a second writable primary.
- After a failover, automatic failover turns itself off, and an alert says how much data could be lost. The database page then offers to rebuild the returned server as a fresh replica, which turns failover back on in the same plan.
- If failover promotes the replica but leaves app deployments unfinished, choose **Review remaining steps** on the database page. Applying that plan finishes the remaining deployments while the new primary stays in service.
- Stopping the agent on the primary's server for more than 30 s also stops the database's writes. Cordon the server or turn failover off first. If the control server can't be reached, `dockwell agent disarm-failover --stop-primary` stops the primary safely, and **Promote replica** restores it once the control server is back.

## Create servers and a fleet entry on Hetzner

In **Integrations**, find **Hetzner Cloud** and choose **Connect**. Enter a **Project API token** with Read & Write access to the Hetzner project, then choose **Review connection**. An admin approves each Hetzner plan with a passkey.

- On **Servers**, choose **Create on Hetzner**. Enter a **Server name**, check the **Location** and **Server type**, and compare the hourly and monthly prices. Choose **Review server** to see what Dockwell will create. After approval, the server installs the agent and joins the fleet automatically. If setup fails, Dockwell tries to delete the server. If it remains at Hetzner, **Review deletion** on **Servers** shows what to clean up. The server can still incur charges until deleted.
- When removing a provisioned server, select **Delete at Hetzner too** to delete it after evacuation. This also deletes its local disks and backups stored only there.
- For a domain using **Serve from every server** with direct records managed through Cloudflare or Hetzner DNS, open **Traffic path** and choose **Choose Hetzner entry**. Pick **Load balancer** or **Floating IP**, select a pool of Hetzner ingress servers, and choose **Review entry**. TLS still terminates on the servers and they see visitors' original IP addresses. A floating IP goes to one server at a time in its location. IPv6 keeps using direct records with a floating IP.
- Dockwell keeps the last target during health checks. An ordinary removal of that server restores other healthy servers' direct DNS and waits for the DNS TTL before removing the entry. If no other server can serve the domain, add a server to the pool or remove the entry first. A compromised target is detached immediately. If it was the last target and no other server can serve the domain, Dockwell withdraws the entry's DNS and raises a critical alert.

## Create servers at DigitalOcean

In **Integrations**, find **DigitalOcean Droplets** and choose **Connect DigitalOcean** ([ADR 0146](adr/0146-servers-at-digitalocean-and-vultr.md)). Make a personal access token with **Custom scopes** and only the ones the card lists (**Copy scopes** copies them): `droplet:create`, `droplet:read`, `droplet:delete`, `regions:read`, `sizes:read`, `image:read`, `ssh_key:read`, `tag:create`, `tag:read`, `actions:read` and `account:read`, plus `reserved_ip:create`, `reserved_ip:read`, `reserved_ip:update`, `reserved_ip:delete` and `byoip_prefix:read` for a reserved IP. A full-access token also reaches DigitalOcean DNS, volumes and every other product. The check only reads, so connecting creates nothing billable, and the token stays bound to the team, or user, it was made for.

- On **Servers**, choose **Create on DigitalOcean**. Pick a region, a size of at least 2 vCPU, 2 GB and 20 GB, and Ubuntu or Debian, then review the plan. It lists the hourly and monthly price; DigitalOcean bills from creation while the Droplet exists, stopped or not. An admin approves it with a passkey, and the Droplet installs the agent and joins with a one-time ticket that only its own address can use.
- Dockwell acts on a Droplet only by the ID DigitalOcean's create answer gave it. It never deletes by tag. If that answer is lost, **Servers** says DigitalOcean didn't say whether it created the server, and the **Cloud server needs review** alert opens. Dockwell searches for 24 hours for Droplets carrying the create's tag and refuses their join. Choose **Review** to see them, pick the ones to delete, and choose **Review deletion**, or **Review closing it** to keep them. If a search finds another Droplet after you made the plan, the plan is refused, so review a new one.
- A Droplet waiting on a deletion DigitalOcean hasn't confirmed stays on **Servers**, with its alert, until DigitalOcean confirms it gone. Dockwell retries every hour. A token for the same team or user can replace a revoked one to finish it. You can't disconnect DigitalOcean while one is open.
- When removing a server, select **Delete at DigitalOcean too** to delete it after evacuation. This also deletes its local disks and backups stored only there. Snapshots made from it stay at DigitalOcean and are still billed; the plan counts them. A server you remove but keep at DigitalOcean stays on **Servers**, under **Kept outside the fleet**, with what it's billed and **Delete at DigitalOcean**.
- Viewers see that a create needs review, not its candidates, addresses, tags or prices.

### A reserved IP as the fleet entry

A DigitalOcean reserved IPv4 address can be the entry for a domain that uses **Serve from every server**, the way a Hetzner floating IP is ([ADR 0148](adr/0148-fleet-entries-at-digitalocean-and-vultr.md)). **Traffic path** offers **Add a reserved IP** when at least two Droplets Dockwell made share a region and a `pool` label, and the account has no reserved IP entry in that region yet. Pick the region and pool, then review the plan: it lists the address's price, and an admin approves it with a passkey.

- **IPv4 visitors reach one server through the address.** IPv6 visitors keep the servers' direct records. The address's record is published through Cloudflare or Hetzner DNS, not DigitalOcean DNS.
- **It moves only when its server has failed:** three failed health checks in a row, a server offline past the fleet's limit, a compromised server, or one a change takes out of the pool. It moves to a server in the pool that's shown serving and has no other reserved address. Moving it can interrupt IPv4 connections.
- **Dockwell moves it, and nobody else.** If the address shows up on another server without Dockwell moving it, or disappears, the entry shows **Needs review** with an alert at once. **Check again** reads it afresh, and **Keep it on \<server\>** accepts a server Dockwell made.
- **Each account has one reserved IP entry per region.** A second one in that region is refused, with the reason.
- **Removing it.** **Use servers' own records** puts the servers' direct records back first, through the fleet guard. Then choose **Delete the reserved IP**, or **Keep it at DigitalOcean**, which unassigns the address and stops managing it. DigitalOcean then bills it while it's unassigned, and the plan says how much.
- **Nothing billed is lost from view.** If DigitalOcean's answer to a create is lost, **Servers** lists the region's unassigned addresses as candidates, with **Review**. Dockwell never takes one on by itself, and deletes only the ones you name. An address you keep, retire or release stays on record until DigitalOcean shows it gone, and you can't disconnect DigitalOcean while one is open.

## Create servers at Vultr

In **Integrations**, find **Vultr** and choose **Connect Vultr** ([ADR 0146](adr/0146-servers-at-digitalocean-and-vultr.md)). Enter an API key. A key reaches the whole Vultr account, so use a Vultr user with a policy for compute instances, and under **API access control** in Vultr allow only the addresses the sheet lists (**Copy addresses** copies them). Vultr has no scopes to read, so the sheet shows creating, deleting and tagging servers as not checked. A key refused from an address you haven't allowed says which addresses to allow.

- Vultr has no account ID. A new key must read every server Dockwell recorded there; while there's none, the plan shows the account's name and email for you to confirm.
- On **Servers**, choose **Create on Vultr**. Pick a region, a plan of at least 2 vCPU, 2 GB and 20 GB, and Ubuntu or Debian, Ubuntu 24.04 first. The plan lists Vultr's monthly price; Vultr bills from creation while the instance exists, stopped or not. Dockwell never keeps or logs the root password Vultr returns.
- A lost create, a deletion Vultr hasn't confirmed, and **Delete at Vultr too** work as at DigitalOcean. Snapshots made at Vultr stay, and are still billed.

### When a key is revoked

If the key a provider's servers were made with is revoked or can no longer read them, an install admin can open the provider's card in **Integrations** and select **Retire what Dockwell can't check** while replacing the key or disconnecting. Retiring deletes and adopts nothing: it closes Dockwell's records of those servers, says they may still exist and be billed, and keeps an alert up for 7 days. Each retired server stays on **Servers** as **Retired, may still be billed**, with **Check at <provider>**, until a key for the same account finds it gone.

## Not yet

- Returning a pair on its own when an endpoint is behind NAT, shared with another peer, or open to any source. For now, choose **Switch to** on the pair.
- Cross-server links to MongoDB replica sets, or to Redis Cluster and Sentinel.
- Switching a domain that a DNS provider published, or was released from one, to **You keep the records**.
- Reserved IP entries at Vultr, more than one DigitalOcean entry per account and region, and DigitalOcean or Vultr load balancers as entries.
- Moving zone-wide batches, wildcard certificates or Hetzner Cloud entries between DNS providers (later slices of [ADR 0138](adr/0138-moving-a-live-fleet-domain-between-dns-providers.md)).

The [milestones](https://github.com/Dockwell/dockwell/milestones) show what's next.
