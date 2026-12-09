# 0134. An app's database on another server

- Status: Accepted. Amends [ADR 0084](0084-what-an-app-needs-met-by-a-new-service-one-you-run-or-a-connection.md), where a server you run is shared only with apps on the server it runs on, picking one elsewhere moves the app, and a change that leaves a link's two ends on different servers is refused; [ADR 0090](0090-removing-a-server-and-marking-one-compromised.md), where a removal's plan says nothing of links to other servers, and marking a server compromised leaves the database passwords it held as they are; [ADR 0117](0117-a-private-network-between-servers.md), where traffic between environments crosses the private network only through a subnet link an install admin reviews; [ADR 0118](0118-a-small-scheduler-replicas-pools-cordon-and-drain.md), where any server that fits may take a replica; [ADR 0119](0119-postgresql-read-replicas.md), where a promotion refuses a link from another environment and checks no reader's reach; [ADR 0120](0120-fleet-ingress.md), where fleet ingress keeps sending to a replica that answers; [ADR 0121](0121-private-service-names-relay-and-key-rotation.md), where a linked name is answered only through a subnet link; and [ADR 0124](0124-moving-service-data-between-servers.md), where a move refuses a link from another environment and lost-replica recovery may place a replica where its database can't be reached.
- Date: 2026-12-09
- Follow-ups: #573.

## Context

On 2026-11-12 the owner called connecting an app to a database on another server a must, once fleet management was more mature (#573). ADR 0084 met an app's database need three ways and left this out: "On another server, not yet". What's true on main now:

- **Sharing stops at the server.** The need picker greys a database on another server, "Runs on another server" (`CATALOG_DATABASE_BLOCK_OTHER_SERVER`), and `ConnectDatabase` refuses one with `other_server`. On one server, an app reaches a database in another environment through a link network: an internal /29 that the database and the app's readers join in place, and no other service, where the database answers to the need's name.
- **The fleet has a private network.** Kernel WireGuard between servers, a /20 of container addresses for each server, and bridges leased to environments (ADR 0117). Containers reach each other across servers only within their environment, or through an explicit link of two subnets, both ways and on every port, which an install admin reviews with a passkey. Each pair of servers picks a path, public IPv4 or IPv6, Tailscale, or a relay, and falls back on its own ([ADR 0127](0127-paths-for-the-private-network.md), which also designs a Cloudflare Mesh path, not built yet). Agents keep the policy while the control plane is away.
- **Services have private names.** `api.production.dockwell.internal` in the caller's environment, and `api.production.shop.dockwell.internal` through a subnet link, answered on every server from live placements for 5 s at a time, with NXDOMAIN for a name the caller can't see (ADR 0121).
- **Fleet ingress already opens narrow paths:** one ingress server's address to one replica's address and port, TCP alone, open at both ends, derived by a keeper from a route a developer planned (ADR 0120).
- **A database stays where its data is.** The scheduler pins a stateful service and says why (ADR 0118). Read replicas run on other servers in the same environment, with the primary's address pinned on its bridge, and an app in that environment may read from one at its address (ADR 0119, [ADR 0123](0123-sql-and-key-value-read-replicas.md)). A move copies a service's volumes to another server, and a promotion or a move writes the new address into each link in the database's environment and refuses one from another (`RepointServiceLinks`). Lost-replica recovery, once an install admin turns it on, places a stateless replica again on its own (ADR 0124).
- **The install sheet offers only databases from Dockwell's own catalog** to share (#1103), and deleting a database other apps use is refused, with a way out (#1081, #1084).

What's missing: a link whose two ends run on different servers, a way through the private network as narrow as a link network, and a measure of how far apart two servers are.

## Decision

### What can be shared across servers

- **What each way shares on one server, under the same rules.** The install sheet's Use one you have shares PostgreSQL, MySQL, MariaDB, MongoDB, Redis 6.2 and later, and Valkey, from Dockwell's own catalog (#1103). Connect a database shares PostgreSQL, MySQL, MariaDB and ClickHouse, any that Dockwell runs from an official image ([ADR 0038](0038-databases.md)) in a project the person may change, and Redis and Valkey only as a read link to a replica in its own environment, as now. A database on another server is greyed for the same reasons as one on this server, such as "Nextcloud signs in to it as its administrator", and those reasons come first.
  - Why: where a database runs doesn't change who changes it. #1103 keeps another catalog's upgrades away from a shared database, and that holds on any server.
  - Turned down: only Dockwell's catalog across servers, for Connect a database too. An imported app whose database a move put on another server would have no way to keep using it.
- **Engines arrive one slice at a time,** PostgreSQL first, by both ways. Until an engine's slice lands, its databases on other servers keep `OTHER_SERVER`.
- **A connection doesn't change.** It's used at its own host and port from each server the app runs on, which ADR 0084's check proves.
- **A database placed on several servers stays greyed** (`MULTIPLE_SERVERS`), as each would be a copy of its own. A read replica stays ADR 0119's: a read link serves apps in the replica's own environment, across servers as now, and one from another environment stays refused.

### How the app reaches it

- **By its private name, at its own port.** The link sets the host to the database's private name: `shared-db.production.data.dockwell.internal` for one in another environment, `shared-db.production.dockwell.internal` for one in the app's own. The port is the one the database listens on in its container, such as 5432 or 3306, as on one server. The address and the URL are written from those, as ADR 0084 writes its parts. The link keeps the name it gave (`Link.private_name`), so the engine knows its values are a name's.
  - Why: a name follows the database. A move to another server (ADR 0124) or a promotion (ADR 0119) changes its address and not its name, so the app's values stay, and nothing in another project restarts for it. Variables shows the same name (ADR 0121).
  - What it costs: renaming the database's service, environment or project changes the name. The rename's plan takes each linked app in, writes its values again and restarts it as Dockwell's own item, counted where the reader can't see it, and waits for an admin where one of those apps is protected; the plan says so. A rename is rare and a move isn't, which is why the name wins.
  - Turned down: the address, as a replica's read link has it. Each move and promotion would rewrite the app's values and restart it, as an item in a project the person moving the database may not hold, and a protected environment there would hold the move up.
  - Turned down: the need's name, `db`, as on one server. Only Docker's resolver on the database's own server knows it, and a resolver alias for each link would answer one environment's name to another.
- **Within one environment, nothing new opens.** The environment's own traffic already crosses servers (ADR 0117), and the resolver already answers the short name to the whole environment (ADR 0121). A link within one environment reaches its database as every service of that environment can, as on one server, where they share the project's network. The port paths and the resolver rule below are for links across environments alone.
- **Across environments, through a port path that admits the link's readers alone.** The private network admits each such link as one path for each server the app runs on: from the app's services that read the link on that server, to the database on its port, over TCP, with new connections in that direction alone. The control plane derives the paths from links and where their ends run, as fleet ingress derives its paths from routes, so a path is no revision of its own: the link and the placements it follows are. Each agent keeps its paths with its policy, so they hold while the control plane is away. This amends ADR 0117: beside an environment's own traffic and the subnet links an install admin reviews, the private network opens a link's one port to its readers.
  - **The agent on the app's server keeps the readers.** `MeshPortPath` names the services that read the link. The agent keeps, for each path, an nftables set of its own containers on the path's bridge that Dockwell's labels place in the link's environment and in one of those services, each with its address, its MAC and its port on the bridge. A service's spec can't set those labels, and Dockwell sets them on every container it makes. The agent fills the set from Docker's list as it takes the policy, as it starts, whenever Docker's event stream connects again (as after Docker restarts), and every 30 s. Between reads it follows Docker's events: a reader's endpoint joining the bridge adds it, which happens before the reader's process starts, and the endpoint leaving or the container going takes it out. A full read never puts back an entry that an event newer than the read took out, nor takes out one that such an event put in. It needs nothing from the control plane for this, so a reader that Docker or the agent remakes while the control plane is away is let through at once, and each of an app's servers keeps its own replicas.
  - **The sets survive the table's loads.** The agent loads the private network's table whole, on each policy change, flush recovery and lease expiry, and writes each set's current members into every load, so a load never empties one.
  - **The set starts empty.** Until a reader runs on that server, the path admits nothing and the resolver answers the name to no one. A connection a reader opens in the moment before it's in the set is dropped, not refused, so TCP sends it again a second later. A query for the name from an address on the path's bridge that isn't in the set yet makes the resolver read that bridge's endpoints from Docker before it answers, once a second at most for a bridge. If it still can't tell, it answers SERVFAIL, which resolvers try again, and never NXDOMAIN, which an app takes as final. With the agent stopped, the kernel keeps the set as it was, and a reader that comes back with another address can't connect until the agent is back.
  - **Each reader is bound to its own port on the bridge, every packet of it, and its ARP.** In the bridge family's prerouting hook, which sees every frame a port sends, the agent lets a reader's port send only the reader's own MAC and address, and claim by ARP only that address, as libvirt's no-spoofing filters do. It drops a frame from any other port that carries a reader's MAC or address, or claims a reader's address by ARP. And it marks each frame from a reader's port with its own address with a packet bit of its own, 0x0800, which the forward chain then asks of every packet onto the path, the first of a connection or not. So no other container on that bridge can open a connection as a reader, slip a packet into a reader's connection, or take a reader's replies by claiming its address. 0x0800 joins the private network's bits, 0x0080 to 0x0400, which other software on the host must avoid, as ADR 0117 says.
  - **The database is bound to its own container the same way.** The database's end admits a path only while the container that holds the pinned address is the database, by its labels, and binds that container's port, MAC, address and ARP as the app's end binds a reader's. Packets of the path leave the bridge only through that port. So a path never leads to another container, even one Docker has given the database's address.
  - **The rules.** At the app's end, with the agent's binding above:
    - `iifname <bridge> oifname dockwell-mesh meta mark & 0x0800 == 0x0800 ip saddr @<readers> ip daddr <database> tcp dport <port> ct state { new, established }`, setting the forward mark so `preserve_source` keeps the reader's own address;
    - `iifname dockwell-mesh oifname <bridge> ip saddr <database> tcp sport <port> ip daddr @<readers> ct state established`, for the replies.

    At the database's end, with the database's binding:
    - `iifname dockwell-mesh oifname <bridge> ip saddr <the app environment's subnet on that server> ip daddr <database> tcp dport <port> ct state { new, established }`, leaving through the database's port alone;
    - `iifname <bridge> oifname dockwell-mesh meta mark & 0x0800 == 0x0800 ip saddr <database> tcp sport <port> ip daddr <that subnet> ct state established`, for the replies, with the forward mark.

    The database's end can't know another server's container addresses and doesn't need to: WireGuard's allowed addresses tie that subnet to the app server's key, and that server's agent narrows it to the readers. A path binds server, environment and subnet at both ends, as a subnet link does, so a lease handed to another environment later grants nothing. Like every rule of the private network, the agent puts these back after a flush, and the independent guard holds while it does (ADR 0117). The forward chain ends in a drop, so an end whose rules fail to load fails closed.
  - **So the path reaches what a link network reaches on one server:** the link's readers, and no other service of their environment. Unlike on one server, the app server's own processes and a workload on its host network can't use it at all.
  - **If the binding can't be proven.** Slice 1 proves first, on the kernels CI and the owner's servers run, that the bridge's prerouting hook sees what a reader sends to its bridge's own address, as ebtables' anti-spoofing has relied on for years. If it can't on some kernel, the slice says so, and what's left is this: a container of the app's environment on the app's server that doesn't read the link could open a connection as a reader, with a forged address and an ARP claim, and read a reader's replies. It would still need the password. The decision on the install admin (below) then goes back to the owner with that risk named.
  - **The resolver answers the name only to the set's addresses.** This amends ADR 0121, which answers a linked name only through a subnet link.
  - Turned down: the subnet link ADR 0117 has. It opens both environments to each other on every port, both ways, which ADR 0084 turned down as joining two projects' networks.
  - Turned down: the app environment's bridge as the source, as this record first had it. Every service of that environment on that server would reach the database, where a link network on one server keeps to the readers.
- **The database's address is pinned, with no restart.** The container's `postgres_primary_address`, which ADR 0119 and ADR 0123 use for every engine, takes the address the database has now on its environment's bridge. The agent reads a container whose endpoint on that bridge holds the pinned address as pinned already, whether it was made with the pin or not, so recording the pin changes nothing that runs. A rollback takes the pin off the same way, with no restart.
  - **Until Dockwell next makes the container, Docker doesn't hold the address for it.** The next time Dockwell makes it, for an update or a remake while the control plane is away, it makes it at that address, and from then on Docker holds it. If Docker gives the database another address first, as it may when Docker itself restarts:
    - where the pinned address is free, the agent makes the database again there, as any drift is put right;
    - where another container holds it, the agent leaves the database running, its paths admit nothing (above), and it reports "shared-db came back at another address", with Redeploy shared-db: a plan that pins a free address. Links hold the name, so no app restarts, and the paths follow.
  - Why: a database remade while the control plane is away keeps the address that its name and its paths hold.
  - Turned down: remaking the container to pin it, as a replica's primary is. It would end every sharing app's connections to record an address the database already has, and a rollback would remake it again.
  - A database on networks of its own can't be pinned (a pin takes the environment's bridge alone), and is refused with a way forward (below).
- **On the database's own server, the link network stays.** A reader there, in another environment, joins the link network as today, where the database answers to the link's private name. Docker's own resolver gives it the local address, and no path between two bridges of one server is needed.
- **Ends that come apart.** A link that holds the need's name, made while both ends shared a server, gets the private name in the plan that first puts a reader on another server from its database: a scale, a drain, a placement, a removal's move, or a move of either end. That plan writes its values again and restarts the app, as Dockwell's own item where the app is in another project. Once a link has the private name, it keeps it, wherever its ends go.
- **An app on several servers gets the same values everywhere,** the name and the port. Each server it runs on gets its path, and that server's agent keeps its own readers.
  - `depends_on` on the database holds only where both run on one server. Elsewhere the change's order, with the database's steps first, and the check as it applies (below) stand in for it.
  - A need met new beside an app placed on several servers makes its database on one of them, the one the scheduler ranks first, and says why: "shared-db runs on web-1: most free memory". The row's Advanced picks another.

### Checked before the plan

The picker and the plan check each server the app runs on, or will, against the database's server, over the path the private network chose for that pair.

- **Refused, greyed with why and a way forward:**
  - The two servers aren't both on the private network: "web-1 and vps-2 aren't on a private network, so blog can't reach shared-db". An install admin gets Set up private network, which opens the private network's own review. Anyone else reads the state. (`NO_PRIVATE_NETWORK`)
  - They are, and the pair isn't running now, as ADR 0117 says of a peer: "web-1 has no working path to vps-2 since 10:02, so blog can't reach shared-db", with Open private network. (`NO_PRIVATE_PATH`)
  - The database was deployed before the private network, on a bridge it doesn't lease: "shared-db was deployed before the private network, so other servers can't reach it", with Redeploy shared-db, a plan that ends its connections once and names whose they are, as a count for apps the reader can't see. (`NETWORK_PREDATES_MESH`)
  - The database runs on networks of its own: "shared-db runs on networks of its own, so its address can't be kept", with Put shared-db on its environment's network, a plan that changes its networks and names each service that reached it over the old ones. Where one of them is a network Dockwell doesn't manage, the words say so, and the way forward is Use another database. (`OWN_NETWORKS`)
  - A service of the app that reads the link runs on a network the private network doesn't carry, one with addresses of its own, an internal one or another project's: "blog runs on a network of its own, which the private network doesn't carry", with Put blog on its environment's network, a plan as above. On the install sheet, where the app isn't made yet, the words name the entry's own network, and the ways forward are a database on the app's server or a new one. (`APP_OWN_NETWORKS`)
  - A service of the app that reads the link runs on the server's own network: "blog runs on the server's own network, so it can't use a private network path", with Put blog on its environment's network, which an admin plans, as a workload on the host's network is an admin's (ADR 0049). (`APP_HOST_NETWORK`)
  - The database is being moved or promoted: "shared-db is moving to vps-3", with Open the change. (`MOVING`)
  - The database is stopped or failing its health check, so its name has no address: "shared-db is stopped", with Start shared-db, or "shared-db is failing its health check", with Open shared-db. (`NOT_SERVING`)
  - Either server isn't connected, or its agent can't keep port paths: `SERVER_NOT_CONNECTED` and `AGENT_UPDATE_REQUIRED`, with their actions, as now.
  - A reader of the app's deployed before the private network, on an older bridge or without its resolver, isn't refused: the link's plan restarts the app anyway, and the restart redeploys it onto a leased bridge with the resolver, as ADR 0117 and ADR 0121 do a redeploy.
- **Warned, never refused, for distance.** Each agent reports the round trip of the echo it already sends each peer every 4 s (ADR 0127). The picker shows it as the link's state, beside the server. Under 10 ms it's a fact on the card. From 10 ms it's a warning on the card and a note in the plan: "shared-db is 41 ms from web-1, so each query waits that long, and a page that makes 30 queries one after another takes over a second more", with two buttons: Run on vps-2, which plans moving the app there where the scheduler lets it, and Use a database on web-1, which opens the picker on web-1's databases. A path through a relay is a note: "web-1 reaches vps-2 through vps-3, which carries it encrypted." A round trip not measured yet reads as that.
  - Why warn and not refuse: the person may mean it, as for a report that runs once a night, and nothing breaks. Refusing would make Dockwell guess how many queries an app makes.
  - Why 10 ms: a server in the same city is under 2 ms, and one on the same continent 10 to 40 ms. WordPress makes dozens of queries a page, one after another.
- **As it applies,** the plan checks it all again, and its steps go in this order:
  1. The app's user, on the database's server, and the database's pin.
  2. The app environment's bridge on each of the app's servers, in a step of its own before the app's, as the container driver would make it with a first container. So a new install, whose app is the first of its environment on that server, has a bridge to open the path from. ADR 0117 takes a bridge's advertisement only for an environment with a live deployment on the server; this is its one exception: the control plane also takes it where the change applying places a reader of a carried link, so the path the reader waits for can open from a bridge made just before it.
  3. The path. The engine waits until both agents report a policy that holds it, as fleet ingress waits for its paths.
  4. The app's step. Its readers enter the set as their endpoints join the bridge.
  5. The app's health gate and the link's check, which wait for the path to be held. The agent on each of the app's servers checks the link from one of the app's readers: it resolves the name as the app's resolver answers it, connects to the port, and reports the round trip. A check that fails within 30 s fails the step, and the change rolls back, as a failed health check does.
- **After:** the agent on each of the app's servers checks each link every 60 s, while the control plane is away too, and keeps the last answer. A failure has one of these problems, each with its words and action on the app's page and the database's:

  | Problem | Words | Action |
  | --- | --- | --- |
  | `NOT_ANSWERED` | "shared-db isn't running, so its name has no address" | Start shared-db |
  | `NO_PATH` | "web-1 has no working path to vps-2" | Open private network |
  | `REFUSED` | "shared-db doesn't take connections on port 5432" | Open shared-db's logs |
  | `TIMED_OUT` | "shared-db didn't answer within 5 s" | Open private network |
  | `ADDRESS_TAKEN` | "shared-db came back at another address" | Redeploy shared-db |
  | `AGENT_OUTDATED` | "web-1's agent can't keep this link's path" | Update the agent on web-1 |

  A built-in alert, "can't reach its database", opens after 2 minutes of failure, naming the app, its server, the database's server and the problem. A fallback of the path commits within 20 s (ADR 0127), so it raises no alert.

### Credentials and TLS

- **The app's own user, as ADR 0084 makes it.** The database's server makes it, in the database's environment, with its password a secret there, which the app reads by `from`. The secret is sealed to each server that runs what uses it ([ADR 0022](0022-secrets-encrypted-at-rest.md)): the database's server for the user, the app's servers for the app. Nothing new crosses an agent's connection.
- **No user is tied to an address.** The engines' own rules, PostgreSQL's `pg_hba` lines and MySQL's `user@host`, aren't narrowed to the app's servers.
  - Why: the path already limits who reaches the port, and an app's addresses change with its replicas, so every scale or move would rewrite users on another server.
- **Trusted inside WireGuard, for every engine, with no TLS.** Every path in the code, public IPv4 and IPv6, Tailscale and the relay, carries Dockwell's WireGuard datagrams, which encrypt and authenticate traffic between the two servers' keys, and the relay holds no inner keys (ADR 0121). Any path added later carries WireGuard's datagrams and never the inner packets, Cloudflare Mesh's included, so this stays true. A need's TLS part is written with its off word, as on one server, and the engines still run without TLS (ADR 0038).
  - **Where it's in the clear:** inside each of the two servers, on the environment's bridge and the inner side of the WireGuard device. There, root and a workload on the host's network, which only an admin runs ([ADR 0049](0049-roles-and-invites-by-project.md)), could read it. The bindings at both ends keep every other container from taking the traffic: on the app's server, the app environment's containers that don't read the link, and on the database's server, the other containers of the database's environment, can't claim a reader's or the database's address, MAC or ARP. If slice 1 can't prove the binding (above), the app environment's other containers on the app's server could read a reader's traffic, which a link network on one server doesn't allow. PostgreSQL's SCRAM never sends the password. Redis's and Valkey's AUTH sends it as it is, which slice 3's plan note says.
  - Turned down: TLS on every link across servers. It takes a certificate authority, a certificate for each database and its renewal, and each app's own TLS words, to guard the two servers' insides, which root reaches on one server too.
- **Redis and Valkey ACL users don't change.** The database's server makes each, holds it to its key prefix and gives it back after a restart, as now. Redis has no rule for where a user signs in from, so the path is what limits who reaches it. Sharing a Redis across servers is the same choice of keeping apps apart or not (ADR 0084), with the round trip on the card, as a cache is the engine distance hurts most.

### When either server is offline

- **The database's server, or the path, is down.** New connections fail. The resolver on the app's server drops the name of a peer it can't reach (ADR 0121), so the app reads "host not found" or a connection that times out, as it would on one server with its database stopped. The app's page shows the problem with its action, and the alert opens after 2 minutes. The path falls back on its own as ADR 0127 says.
- **The app's server is down.** Nothing changes for the database. Its page lists the app with its server's state. A change of the database that restarts the app there, such as a new password, can't take that item in, and says so without naming what the person can't see (ADR 0084).
- **The control plane is away.** Both agents keep the path, the readers, the name and the pinned address, and the checks go on. Nothing in the link needs the control plane.
- **What Dockwell doesn't do on its own:** start another database, promote a replica, point the app elsewhere, restart it, or drop its user. Promoting a replica stays a person's choice, with a passkey (ADR 0119). The app's page offers it where the database has one, beside Use another database.
- **What it does on its own: route around.** Where an app runs on several servers and its link fails from some of them, fleet ingress passes over the replicas there while another replica's link answers, and lists them again once theirs answers. It never passes over all of them, as with any failing replica. This amends ADR 0120.

### Moves, backups, deletes and undo

- **Moving the app keeps the link.** Every change that places a reader checks reach from where it goes:
  - A scale, a drain, a placement, ADR 0124's move and its lost-replica recovery, which has no person to read a refusal, go through the scheduler: a server with no working path to a database the service reads may not take it, with why, "web-3 has no private path to vps-2". The database's own server may, as a reader there joins the link network. This amends ADR 0118 and ADR 0124.
  - A removal that moves apps to a server it names, which doesn't go through the scheduler, is refused with the same why where that server has no working path, and the person picks another.
  - Where nothing fits, the reason has its own fix, Open private network, in recovery's alert and in a drain's "Left on" note, not the fix for missing capacity.
  - The paths follow the app.
- **Moving the database keeps its name.** A move (ADR 0124) checks reach to where the database goes from each of its readers' servers, and is refused with why where one has no working path: "web-1 has no working path to vps-3, so blog would lose shared-db", with Open private network. Once it moves:
  - a link with the private name keeps its values, and nothing restarts. Its apps' connections end at the cutover, as on a restart, and they connect again by the name;
  - a link that holds the need's name, in the database's environment or another, gets the private name, with its values written again and its app restarted as Dockwell's own item, once (`RepointServiceLinks`, which now does this rather than refusing a link from another environment);
  - a link that holds an address, such as ADR 0119's read links, is repointed to the new address, as now.

  The paths follow the database, and its new address is pinned on its new bridge, as ADR 0124's move pins it. This amends ADR 0124.
- **A promotion does the same with its links,** and checks reach from each reader's server to the promoted replica. A reader with no working path is a warning, not a refusal, as a person may need to promote in an emergency: "blog on web-1 has no working path to vps-3, so it loses shared-db". This amends ADR 0119.
- **Backups** stay on the database's server. A linked app's own dumps (ADR 0084) are taken there and listed on the app's page. An app's update that dumps its database first takes that step on the database's server, so while that server is away the update waits for a person, who may skip the backup. A whole restore of the database names every linked app, on any server, as ADR 0084 says.
- **Deleting the database doesn't change.** A link names the database wherever it runs, so the refusals of #1081 and #1084 and their way out hold.
- **A removal that cuts links warns.** Removing the database's server, as one that died, or an app's server whose apps aren't moved, names each link it would cut as a warning on its plan, with Move shared-db and Use another database beside it. A plan with a warning asks for its typed code beside the passkey, as ADR 0090 and [ADR 0028](0028-the-plan-sheet.md) ask of every such plan. Someone who can't see a linked app reads a count. No plan on main turns the private network off or takes a server out of it alone; one that comes later warns the same way. This amends ADR 0090.
- **Marking the app's server compromised sets new passwords and ends sessions.** The server held, sealed to it (ADR 0022), the password of each database user a link across servers gave an app there. So the plan that marks it sets a new password for each such user, as ADR 0038's `ChangeDatabasePassword` does, and in the same step ends every session that user has open, as a restore's lock-out does (ADR 0084): `pg_terminate_backend` on PostgreSQL, `KILL` on MySQL and MariaDB, `CLIENT KILL USER` on Redis and Valkey, and its sessions on MongoDB. That closes what the old password still opens: a database's external access (ADR 0038), a copy someone took, and a session already open.
  - The app's replicas on other servers restart with the new password, after the database's step. The install admin who applies a removal holds every place (ADR 0090), so protection doesn't hold these restarts back, and the plan applies whole.
  - A link whose need keeps its password set once (ADR 0084) can't take a new one without cutting its app off, so the plan names it, says its old password still signs in, and offers Rotate anyway beside it, which adds the new password to the plan (`rotate_set_once`).
  - The new password is a step on the database's server. A database server whose agent is away from the control plane may go on trusting the compromised server's key until it reconnects (ADR 0117), and the new password lands there no sooner, which the plan says.
  - The revocation itself isn't held back. This amends ADR 0090.
- **Undo** is as for any change. Undoing a link takes its values and paths away and drops the user it made, which only a person applies (ADR 0038).

### Who may

- **The roles ADR 0084 asks for, and nothing more.** A developer in the app's environment and in the database's, as every field that reaches another environment asks; an admin, with a passkey, where either is protected (ADR 0049). Roles are by project, and a server is a property, so a link across servers takes what the same link takes on one.
- **Decided: no install admin, and no passkey of the link's own.**
  - Why: the path, bound to the link's readers and to the database's container, reaches what a link network reaches on one server, which needs neither. It's derived from a link that takes a role in both environments, as fleet ingress's paths are derived from a route a developer plans (ADR 0120). The passkey stays the one confirmation of a step-up, where protection asks for one.
  - On the condition that the install admin sees every path through the network they own. The private network card lists each port path: which app, in which environment, on which server, reaches which database on which port, with its readers' state. Every plan that opens a path says so in a line, such as "Opens shared-db's port 5432 on vps-2 to blog on web-1": a link's, a scale's, a drain's, a removal's move, and lost-replica recovery's entry on Activity.
  - If slice 1 can't prove the binding (above), the path reaches further than a link network, and this decision goes back to the owner with that risk named.
  - Turned down: an install admin's review for each link, as ADR 0117 asks for a subnet link. The same link would take a developer on one server and an install admin on two, and the PRD has more servers add choices, never change a habit.
  - The alternative the owner may choose instead: a switch in the private network's own review, "Database links may cross servers", which an install admin turns on once, with a passkey. Until it's on, a database on another server reads as `NO_PRIVATE_NETWORK` does, with the switch as the install admin's action.
- **A token** may plan a link across servers where it may plan the same link on one ([ADR 0071](0071-api-tokens-narrowed-to-projects-and-a-role.md)).
- **Seeing:** the round trip in the picker and on the app's page is the link's state, shown to whoever may use the database, not the servers' statistic. The private network card's figures stay the install admin's. The database and its project follow ADR 0084's narrowing.

### The panel

- **The need picker** lists databases on every server: those on the app's server first, then those on other servers by round trip, nearest first, then those that can't be used, each with its code's words and its action (#1108). A card on another server names it with its reach: "On vps-2 · 0.8 ms". For an app on several servers it gives the range, "On vps-2 · 0.6 to 31 ms from 3 servers", and a warning names the far server, with its two buttons. The row's summary carries the server: "Database · shared-db on vps-2 · Change". Reach is read from the servers the app is set to run on, and read again when Runs on changes. Picking a database no longer moves the app.
- **The app's page** shows on each Database card the server and the round trip as facts, and while a check fails, the problem with its action. For an app on several servers, a server gets a line of its own only where it differs, failing or warned.
- **The database's page** lists each app linked to it with the servers it runs on, and a problem where one can't reach it (`InnerDatabase.linked`). `linked_by` stays, for older clients and the CLI. Someone who can't see an app reads a count (ADR 0084).
- **The private network card** lists the port paths, as above, and each peer's round trip, and a plan that would cut a link names it.
- **With one server, none of this shows:** no server names and no round trips (PRD principle 4).
- **The CLI** takes the same choices as now, such as `--needs db=service:data/production/shared-db`, and prints the plan's reach lines and the paths it opens.

### The agent build

- **Nothing new is linked** ([ADR 0023](0023-a-full-build-and-an-agent-build.md)). The private network's firewall (`internal/agent/mesh`) gains the forward rules above at each end, a named set for each path's readers, written into every load of the table and changed between loads element by element from Docker's events, and a bridge-family table of the agent's own that binds each reader's and each linked database's port, MAC, address and ARP. Its flush recovery and the independent guard cover them as they cover the rest. The round trip is a duration on an echo the agent already sends. The check enters a reader's network as the agent's port readings do (`netif.InNetwork`), dials, and answers the name from the agent's own view of that bridge. Users are made, and their sessions ended, as ADR 0038 and ADR 0084 do. `cmd/dockwell/build_test.go` doesn't change.
- **Memory:** a set of a few entries and a few rules for each path, and a check for each link and app server a minute. `make budgets` measures each slice against the agent's 40 MB.

### Numbers

ADR 0134. No migration: links and pins are revisions, and paths and reach follow from them and from what agents report, kept in memory as fleet ingress keeps health. This track holds 680 to 689 in the agent protocol, the resource specs and the public API.

- **Slice 1:**
  - Agent protocol: `Hello.port_paths` 680; `MeshDesired.port_paths` 680 (`MeshPortPath`); `MeshReport.port_paths` 680 (`MeshPortPathState`, with its problem); `MeshHandshake.rtt_micros` 680.
  - Resource specs: `Link.private_name` 680. The pin reuses `Container.postgres_primary_address` (432).
  - Public API: `CatalogNeedOption.reach` 680 (`CatalogNeedReach`); `InnerDatabase.linked` 680 (`DatabaseLinkedApp`); `ServerMeshPeer.rtt_micros` 680; `ServerMesh.port_paths` 680 (`ServerMeshPortPath`); `PlanRemoveServerRequest.rotate_set_once` 680; `CatalogDatabaseBlock` 17 to 24 (`NO_PRIVATE_NETWORK`, `NO_PRIVATE_PATH`, `NETWORK_PREDATES_MESH`, `OWN_NETWORKS`, `APP_OWN_NETWORKS`, `MOVING`, `NOT_SERVING`, `APP_HOST_NETWORK`); `DatabaseService.ListLinkReach`, with `LinkReachProblem`.
  - New messages and enums number from 1.
  - Packet bit 0x0800 for a bound port.
- **Slices 2 to 4** hold 681 to 689.

## What we turned down

Beside what each decision above turns down:

- **The database's external access** (ADR 0038) as the way across. It crosses the internet unencrypted, through a port open to an address list.
- **A network of Docker's across servers,** as an overlay or VXLAN. A second tunnel beside WireGuard, with keys, addresses and an MTU of its own, for what one port path does.
- **Failing over on its own** when a database's server is lost. It needs quorum and fencing, which ADR 0119 leaves to a record of its own.
- **Refusing a database that's far away.** Distance slows an app and breaks nothing, so it's a warning with the numbers and two buttons.
- **Refusing a removal that cuts links.** A dead server could then be removed only after each app was pointed elsewhere by hand, before the restore that would have kept their values.

## Consequences

- An app on one server, or on several, can use a PostgreSQL on another, and later every engine one server shares, checked before the plan with the distance shown.
- Moving a database or promoting its replica doesn't restart apps in other projects whose links have the private name. A rename of the database's service, environment or project does, and its plan says so.
- The private network carries a third kind of path, beside an environment's own traffic and ingress, bound to a link's readers and its database by the agents at its ends. Every removal checks links and names what it cuts.
- Marking a server compromised also sets new passwords for the databases its apps used on other servers, and ends their sessions.
- An app's new connections to a database on another server need its server's agent for the name, as fleet routes need it for their upstreams. While the agent is stopped they fail, and connections already open stay.
- Database traffic between servers is in the clear only inside the two servers, and there to root and an admin's host-network workloads alone.
- Every pair of servers has a measured round trip, which the private network card shows the install admin.

## Order of work

1. This record.
2. **Slice 1, PostgreSQL on another server.** This is the slice that lets an app on one server run against a PostgreSQL on another:
   - first, the proof that the bridge's prerouting hook sees what a reader sends to its bridge's own address, on the kernels CI and the owner's servers run;
   - the agent's port paths, with their readers' sets, the bindings at both ends, the round trip and the checks;
   - the control plane's paths derived from links, the pin with no restart and its repair, `Link.private_name`, the picker's and the plan's checks with every refusal above, the step order for a new install, and the alert;
   - Connect a database and the install sheet's Use one you have, for PostgreSQL, in another environment or the app's own;
   - what keeps the link through changes: reach checks on every change that places a reader or moves the database, the link network's private name on the database's own server, a link getting the private name when its ends come apart, `RepointServiceLinks` for moves and promotions, the removal's warning, and new passwords when a server is marked compromised;
   - the panel's picker, Database card, database page and private network card.
3. **Slice 2: MySQL, MariaDB, MongoDB and ClickHouse,** each by the ways that share it, tried on real Docker across two servers.
4. **Slice 3: Redis and Valkey,** with ACL users and key prefixes across servers, and the plan's note that a cache's password crosses each server's bridge in the clear.
5. **Slice 4:** fleet ingress passing over a replica whose link fails, a new database beside an app placed on several servers, and the end-to-end tests of moves and promotions with links from other environments on real Docker.
