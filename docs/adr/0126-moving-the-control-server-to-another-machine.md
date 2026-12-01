# 0126. Moving the control server to another machine

- Status: Accepted
- Date: 2026-11-30

## Context

Most installs start on one VPS: the control server runs the control plane, its own agent, and every app. An owner who grows a fleet wants the panel and API on a machine of their own, and the first VPS kept as a server, with its apps where they are. Dockwell had no way to do that. [ADR 0073](0073-backing-up-and-restoring-the-control-plane.md) built sealed bundles and generations (slice 1), but not restoring one, and a restore is the wrong tool anyway: it is for a control server that's lost, so it forgets what happened after the bundle and asks for confirmations a planned move doesn't need.

What a move has to hold to:

- **Apps never stop.** The control plane is away for the handover alone; agents run what they have meanwhile ([ADR 0054](0054-the-agent-keeps-its-desired-state.md)).
- **One leader, always.** The old control plane is fenced before the new one serves, an interrupted move leaves exactly one, and nothing secret travels unsealed or lands in a log.
- **The new machine may be behind NAT,** and its ports 80 and 443 may be held by other software.
- **The old control server keeps its identity,** so every app, volume, domain and database stays placed on it and no container restarts.
- Both builds stay as [ADR 0023](0023-a-full-build-and-an-agent-build.md) has them: only the full build can lead, or take a control plane over.

## Decision

### What a person does

1. **On the control server,** Settings, Control plane, **Move control server** (or `sudo dockwell control move --address <new machine>`) asks for the new machine as the servers will reach it: a domain or an IP address, with a port when it isn't 7443. The plan follows what's typed: the steps, each server and how it follows, what to repoint for the panel's domain, and anything that stops the move. The owner starts it with a passkey bound to the plan's digest; at the command line, root on the control server starts it, as root there already holds the install's key. Either way the move is on Activity.
2. **It gives a one-time ticket,** `dwm1.…`, and two commands for the new machine: the install script with `--receive <ticket>`, or `sudo dockwell control receive <ticket>` where Dockwell is installed. A new machine that already made an empty control plane at its install, with no owner and no other server, has it set aside first.
3. **The new machine takes the control plane over,** and its own agent joins as a new server, with nothing placed on it.
4. **The old control server stops leading for good,** and starts again as a server of the new control plane with the same server identity.
5. **Servers follow:** by DNS when the control plane keeps its domain, otherwise each connected agent is told the new address. One that was offline, or runs an older agent, needs `sudo dockwell agent repoint <url>`, which the new panel shows beside it.
6. **Once servers are back,** the owner confirms the move on the new control server, with a passkey. Until then, `sudo dockwell control move undo` on the old control server takes the control plane back.

### The ticket

- It holds the old control plane's agent addresses, the install CA's pin, the move's ID, a 32-byte secret, when it runs out (30 minutes), the new machine's address and the install's ID. The store keeps the secret's SHA-256 alone.
- It works once. A newer move cancels one that waits, and the owner can cancel it.
- It is bound to the plan: the move's record holds the plan's digest, and the address and panel choice the plan named.

### The handover

- **The new machine dials the old control server's agent listener,** which every server reaches already, so it can be behind NAT. It checks the listener against the ticket's CA pin, and sends the move's ID, the secret, an X25519 key it made for this move alone, its hostname and the newest store schema its build opens (`AgentService.ReceiveControl`, which, like `Join`, takes no client certificate).
- **The old control plane checks the ticket** in constant time, refuses a build older than its store before anything changes, and waits up to 10 minutes for a change that's applying, saying so, so a handover never cuts one in half.
- **It fences its store**: no write starts, and the fence waits for those under way. Only the move's own record is written through it. It mints the new generation, `max(now in seconds, current + 1)` with a random ID, as [ADR 0073](0073-backing-up-and-restoring-the-control-plane.md) mints a restore's.
- **It seals its store and key as a control plane bundle,** ADR 0073's format under the recovery passphrase, and sends it in parts of at most 1 MiB, with its SHA-256. The bundle's own key reaches the new machine sealed twice: under a key from the ticket's secret (HKDF-SHA-256, AES-256-GCM), then to the new machine's key with HPKE (X25519, HKDF-SHA-256, AES-256-GCM). TLS pinned to the CA carries all of it. So a bundle copied off the wire opens with neither the ticket nor the machine's key alone.
- **The new machine verifies** every chunk, the store's integrity and foreign keys, its schema and its install, and stages it beside its data directory. Then it asks the old control plane to finish (`AgentService.FinishControlMove`), with the bundle's digest.
- **Finishing commits the move** in the fenced store. The old control plane tells each connected agent where the control plane went, then starts again 15 seconds later, which leaves time for the new machine to ask again for an answer it lost: finishing answers the same again for the same move.
- **The new machine then leads:** its staged store moves into place, under the move's generation, with the move recorded as received, the new address as what it advertises, and the panel's domain as the plan said.
- **A handover that doesn't finish is given back.** Without a finish within two minutes of the new machine having the whole bundle, or if the stream breaks, as the agent listener closes a connection nothing can be written to for a minute, the old control plane lifts the fence and leads again, and the ticket works again while it lasts. One that restarts mid-handover gives it back as it starts. The new machine never leads without the old control plane's word that the move committed, so there is never a second leader. If that word was lost and the old control server already runs as an agent, `dockwell role` there says so, and `dockwell control receive --old-server-moved` finishes from the staged copy.

### The old control server afterwards

- **As it starts again,** it keeps the bundle it sent, sealed, and the bundle's own key, in its agent's folder (`control-moved/`), points its own agent at the new control server, keeps the move's generation, and removes its control plane's folder, so the install's key and the store leave its disk in the clear. A store in Postgres stays where it is, fenced by its move record.
- **It runs as an agent of the new control plane,** with the same identity, certificate and desired-state cache. Nothing it runs is touched: its containers, its volumes and Caddy go on as they were, and the new control plane finds nothing to change.
- **Until the move is confirmed,** it says where the panel went on the panel's old addresses: its loopback address, and the panel's domain while DNS or a tunnel follows, over HTTPS with the panel's certificate it kept. API calls there get a 503 that names the new control server.
- **The sealed copy is kept for 30 days.** Confirming the move has the new control plane ask the old control server's agent to drop the bundle's key (`EndControlWayBackCall`), at once or as it next connects. After that only the recovery passphrase opens the copy, with `dockwell open-backup`.

### Generations, and the fence at the agents

- Every welcome now carries the generation the control plane leads under, with its MAC under a key derived from the install's key. Each agent keeps the highest it has seen, on disk, and follows no control plane below it, nor one with the same number and another ID, nor, once it has seen one, a control plane that names none. Each hello reports what the agent has seen.
- A control plane that hears, with a valid MAC, of a generation above its own stops leading: it fences its store, writes `superseded.json` so it doesn't lead again when it starts, puts it on Activity and says what to do. A report without a valid MAC is logged and ignored, so a server that's taken over can't stop the control plane leading.
- This is the fence ADR 0073 describes for restores, built here with the move's numbers. A restore takes the same welcome and hello fields.

### Undo, and the way back

- **Before the move is confirmed,** `sudo dockwell control move undo` on the old control server opens the sealed copy with the key it kept, puts the control plane back as it was when it moved, under a generation above the move's, and restarts Dockwell. What the new control server changed since isn't in it, and the command says so. Servers come back as each reaches the old control server again: by DNS, or with `dockwell agent repoint`. Every server that reaches it keeps the newer generation, and the new control server stops leading once one of those reaches it.
- **After it's confirmed,** the way back is a move in the other direction, reviewed as any move is, from the new control server to a new machine. Moving the control plane onto a machine that is already one of its servers isn't supported yet.

### The panel's domain

- With a domain, the plan asks how the new machine serves it: by itself, once DNS points there, over HTTPS on 80 and 443 while they're free, or by a tunnel or proxy the owner runs there, which sends it to the panel's loopback address and takes no port. When other software holds 80 and 443, the panel answers on loopback and Settings says why, as for any domain the settings hold ([ADR 0063](0063-the-panels-domain-set-from-the-panel.md)).
- The new machine runs no ingress until a route is placed on it, so it takes no port for apps unless the owner asks.

### Alerts

- A server that doesn't reach the new control server reads as unreachable there, as any server that's away does, so the default server-unreachable alert says so, and the Move panel shows the command that points it there.
- A control plane that stops leading, as a newer one leads, records it on Activity through its fence, and says so in its log. It sends no alert of its own: it records nothing else, and the control plane that leads is the one that alerts.
- Each step of a move is on Activity for admins and the owner: started, handing over, moved, given back or cancelled, received, confirmed, undone.

### Who may do what

- Planning, starting, cancelling and confirming take the owner, in a session. Starting and confirming take a passkey just now, which no choice of how often to be asked loosens. No API token can do any of them. An install admin reads where a move stands.
- At the command line, root on the control server plans, starts, cancels and confirms; root on the new machine receives; root on the old control server undoes. Each is on Activity, as "root on" the server.
- A control plane can't be taken over through the public API: only through the agent listener, with a ticket.

### What a machine, or a person, that's taken over can do

- **Someone who copies the ticket** can take the control plane over within its 30 minutes, once: that is what the ticket is for, so the panel shows it once, and the command line prints it only to whoever runs the move. Cancelling voids it.
- **Someone on the network path** sees TLS to the install's CA, and a bundle and key sealed to the ticket and the new machine's key.
- **A server that's taken over** can claim a higher generation, but without the install's key it can't make a valid MAC, and a claim without one changes nothing.
- **The old control server, taken over after the move,** holds the sealed copy and, until confirmation, the key that opens it: what it held in the clear before the move. Confirming ends that.

### Numbers

Agent fields 620 to 629: `Welcome.generation` 620, `Hello.seen_generation` 620, `Hello.follows_control_moves` 621, `ConnectResponse.control_moved` 620, `Call.end_control_way_back` and its result 622. The public API's `ControlMoveService` is a file of its own, `control_move.proto`, with step-up actions 620 and 621. Migration 0069 adds `control_moves`.

## Consequences

- An owner of one VPS adds a dedicated control server in one command on the new machine, with no app stopped or moved, and the old VPS stays a server with everything on it.
- Two control planes can't both lead the same servers: the old one is fenced in its store before the new one has anything, agents follow only the highest generation, and a control plane that learns of a newer one stops.
- An install reached by an address still needs a command on each server that was offline during a move. The plan says so, and recommends a domain, which turns the next move into a DNS change.
- A move lands the new control plane in SQLite; moving it to Postgres afterwards is ADR 0073's restore, still to come. An old control server on Postgres that's undone comes back on SQLite too.
- Moving the control plane onto one of its own servers, and a move back after confirmation onto the old control server, wait for a later slice, as does an alert when a server hasn't reached the new control server a day after a move.
