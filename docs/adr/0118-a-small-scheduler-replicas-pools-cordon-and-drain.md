# 0118. A small scheduler: replicas, pools, cordon and drain

- Status: Proposed
- Date: 2026-11-28

## Context

The owner's top focus is now multi-server work. The PRD's fleet row (P1) asks for pools, "label-based node groups the scheduler places replicas into; drain, cordon and replace a node". Its principle 7 says "auto placement always says why it chose a server" and "a database with volumes stays pinned and says why". Its risks table asks for a scheduler kept "deliberately small (spread, pin, pool labels; no preemption)".

What was settled already:
- [ADR 0027](0027-health-checks-rollouts-and-rollback.md): a step is health-gated, and a failure rolls the change back. Replicas on one server were left out, and they still are. A service runs one container on each server it's placed on.
- [ADR 0090](0090-removing-a-server-and-marking-one-compromised.md): moving a server's apps elsewhere is edits of placement in one change, the new copy first.
- [ADR 0091](0091-server-labels.md): labels, selectors and their one parser.
- [ADR 0094](0094-fleet-actions.md): a change's steps run one at a time, unless a fleet action's waves run host steps side by side. What's made on a new server is up before what runs on the old one goes.
- `internal/revision/builds.go`: a service built from Git runs on one server until build servers come (F6).

Until fleet ingress (F3), each replica is reached through its own server, as today.

## Decision

### A replica is a service on one server

- **A service runs at most one replica on each server.** Spread is the rule, not a preference: a count is a number of servers. More than one container of a service on a server would need ADR 0027's local replicas, which stay out.
- **`Service.placement` (420)** holds `replicas` (1 to 250) and `selector`, an ADR 0091 selector such as `pool:web`. An empty selector is any server. Only the control plane keeps it: `OnServer` strips it, so changing it alone restarts nothing.
- **Unset is pinned,** as every service is today: it runs on the servers a change names. A placement can be set and unset through `ScaleService`. An edit that leaves it out keeps it (`Edit.SetsPlacement` clears it), so a deploy or a form that doesn't show it scales nothing.

### What the scheduler decides

`internal/scheduler` is a pure function from the fleet and the service to a result. It reads nothing and keeps nothing.

1. **Keep:** each server that runs a replica keeps it while it may. A cordon keeps what runs, and so does an agent that's offline for now. A server leaves when a drain takes it, when it no longer matches the selector, or when its architecture is wrong (ADR 0102).
2. **Too many:** the cordoned go first, then the busiest, then by name. A server that a route reaches the service through is held: it's taken last, and if it must go, the plan is refused, as its domain would reach nothing.
3. **Too few:** new replicas go to servers that may take one. Such a server is in the fleet, matches the selector, isn't cordoned or drained, fits the service's architectures, and has its agent connected. They're ranked by the most free memory in bytes (rounded to 64 MiB, so a sample's jitter doesn't decide), then the most free CPU, then the fewest services, then by name. Bytes, not a share: a 64 GiB server half full has more room than a 1 GiB one half empty. A server whose load isn't known yet comes after those whose load is.
4. **Not enough:** a count the servers that may take one can't hold is refused with fact, consequence and fix, naming each server that may not and why: "api asks for 4 replicas, one on each server, and 3 servers may take one, so it can't run 4 (web-3 is cordoned). Ask for 3, or add a server in pool:web, or uncordon web-3".

There's no preemption, no bin packing and no rescheduling on its own. The scheduler runs only as a change is planned. That's an edit of the service that leaves its servers out, a scale or a drain. What it decides is frozen in the plan, as any placement is, and checked again as the plan applies: a server it adds a replica on that has been cordoned since, that another applying change drains, or that left the selector, refuses the change before anything runs, and planning it again places it where it may go now (`Plan.Gains`). Two changes that move one service can't both apply, as the second finds the service changed by the first and names it. So a server that leaves the fleet gets its replicas placed again at the service's next change, never behind anyone's back (F7 comes later).

### Every placement says why

- **The plan has a `placement` note for each service whose servers change.** Each server that gains a replica gets a line, and so does each that loses one: "api runs on web-2: no replica of api yet, in pool:web, 41% memory free, 80% CPU free; leaves web-3: draining".
- **`GetServicePlacement`** says, server by server, which run a replica and which would under a count and selector to try, and why each does or doesn't ("cordoned", "not in pool:web", "offline"). It changes nothing. It's the app page's live check as the count and the placement change.
- **What can't be scheduled says why** (`pinned_because`), as one whole sentence. A service is stateful, so its data is on its server, when it mounts a volume or a server path, when its image is a database's (`postgres`, `mysql`, `redis` and the others Dockwell knows), or when its containers mount a Docker volume, as the anonymous one an image's `VOLUME` makes, which Docker fills on that server and Dockwell carries across each replace there. Each agent reports where its containers mount volumes, from Docker's own list, with each container's health (`InstanceHealth.volumes`), so a running service, private, built from Git or on a tag that moved, is known with no registry read. A report counts for the server that sent it alone: a server that runs the service with an agent that doesn't report volumes leaves it not known. Where none of the servers it runs on or is about to runs it yet, its image's config is read as an app of its environment pulls it, signed in with its project's registry login, through those servers alone, as ADR 0086 sends a login nowhere else; with none of them connected, it isn't known. What's read is kept 2 minutes, and read outside a plan's transaction, never inside one: a plan that needs a read it hasn't made reads it and plans again. Only an edit that asks to be placed, a scale or a drain, is held to this: a deploy that leaves its placement out reads nothing for it. A service nobody can read either way can't be told, so it's held as stateful, and says so: "Dockwell can't tell whether api keeps data, as acme/api:1's config couldn't be read, so it stays where it runs". No scale, pin or drain adds or moves a replica of a stateful service: setting a placement that would is refused in the same words, and a drain lists it with why. A new one may take its first place, and no more. A service built from Git can't have more than one replica until build servers come.

### Rolling replicas

- **A new revision rolls one replica at a time.** A change's steps run one after another, each with ADR 0027's health gate. A replica that fails stops the change, and the rollback puts every replica back. That's what the engine did already for a service on several servers, and a test now holds it to that for replicas.
- **A service's own steps never take it from a healthy replica to none.** Before a step that removes a replica, or replaces one by stopping it first, the engine asks whether, after it, any replica of the service would be healthy. A replica counts as healthy on its latest observation alone (`HealthService`): healthy, or running with no check, heard since the step began. One this run built or replaced counts on a healthy report heard since its build ended. Nobody being able to say never counts, for a replica built in the run or any other, as an agent that dropped right after a build reads that way; a new container is a change its agent reports at once, so the wait for a fresh replica on a connected agent is short. The replica the step takes down counts the same way: one heard not healthy is nothing to protect, and the step goes, so an app with no healthy replica is moved, scaled down or fixed with a stop-first deploy, as on one server; one nobody can say of yet, as after its agent reconnects or the control plane starts, is waited for, and protected if nobody can say by then. A replica the change deletes later never stays, but one it replaces later serves until its own turn, and the servers where a service's replica stops first to be replaced go those with an unhealthy replica first, each server's steps together and in their order, so a fix of a broken replica goes before the healthy one's turn and never starts before its own server's network or volume. The wait is at most 35 s, a little past one agent report, and gives way to the engine stopping, which leaves the change to resume. If none counts, the step is refused, nothing is stopped, and the change fails with what to check. Deleting the service isn't held, nor is a service on one server. A rollback isn't held: it puts back what ran. Steps on a server's host, such as a reboot or an agent upgrade without a drain, aren't a service's steps, and the gate doesn't see them.
- **Scaling is a plan of which servers gain or lose a replica,** with their reasons. The new ones start before any old one goes.
- **What a replica needs follows it.** Each network the service joins is placed on each server it's added to. When a replica leaves a server that a route reaches it through, as a drain takes it, the route goes to the server it moves to, and the plan says so. Where Dockwell publishes the domain, its record follows in the same plan; elsewhere the plan says the record still points at the server it leaves, with the way to have Dockwell keep it (Integrations), until fleet ingress.

### Pools are labels

- **A pool is the `pool` label:** servers labelled `pool:web` are the pool web. A placement's selector is any ADR 0091 selector, so `pool:web region:eu` narrows further. No new server state, as the PRD's object model has it ("a label-defined group of nodes").
- **The fleet view groups by pool** with ADR 0091's Group by, and plans name the pool beside each placement's reason. The app page offers the pools the fleet's servers are in.

### Cordon and drain

- **A cordon is `ServerHost.cordoned` (420),** beside the labels, kept by the control plane alone (ADR 0091's control-only host). A cordon is a field, not a reserved label: a person editing labels could otherwise lift it by accident, and nothing else groups by it. Cordoning is a revision with a plan that takes no step on the server, and undoing it, or `PlanUncordonServer`, takes it back. Nothing moves back on its own.
- **`PlanDrainServer`** cordons each server and edits each service placed there, so the scheduler moves its replica to another server that may take it. A pinned service moves too, to the server the scheduler picks, as a drain is what asked, and the plan says its pin changes, from which servers to which. Each new replica is up and healthy before an old one goes. A service that keeps its data on the server stays, and so does one no other server can take. The plan says each, with why. A drain that can place nothing new is the cordon alone, with those notes, and one with nothing left to do is refused. Undoing it moves the replicas back and lifts the cordon. A step that fails rolls the change back, as any does. A drained server that's away doesn't hold the drain up: the new replicas come up elsewhere, and what's on the server leaves once it's back, as the change waits for it; nothing rolls the new replicas back. What's taken off it then is the service, whatever version runs there, so a deploy made while the drain waited strands nothing, and a deletion made meanwhile takes the service off that server too, waiting for it as the drain did (`Plan.Defers`), so no deployment there stays live. A service placed on a drained server after the drain was planned would be left there, so applying the drain refuses it, to plan again. A drain that resumes after the control plane starts again keeps what it drains, its order and its new replicas' steps.
- **`Server.cordoned` (420) and `Server.drain_change_id` (421)** say it on every read and on the fleet's stream. A server is draining while a change whose plan drains it applies (`Plan.Drains`). Servers shows Cordoned with Uncordon beside it, or Draining with the change. A server's header menu has Cordon, Drain and Uncordon. With one server there are none.
- **A reboot can drain first:** `PlanRebootRequest.drain` (420) adds the drain's moves to the reboot's change, to servers the change doesn't reboot. It moves only services the scheduler places, which stay where the scheduler put them, as their placement says nothing of servers; a pinned service would be pinned elsewhere for good by a reboot, so it stays, and the plan says it's down while its server reboots, and that a placement would move it. With waves, every new replica comes up and every old one goes before the first wave, so the waves' reboots still go side by side; with one server, its old replicas go just before its reboot. A reboot that drains doesn't cordon, as its edit of the host is the reboot, and its servers take replicas again once back.
- **Cordon and drain are an admin's,** as labels are, and a token may apply them: they take no step as root.

### Surfaces

- **The app page** gains Replicas when there's more than one server. Each server gets a row with its health and the scheduler's reason. A count stepper, held to what the servers that may run it can hold, and a placement picker (Auto, Pool, Matching with any other selector shown and kept as it was set, Servers) check live through `GetServicePlacement`, and Review plan plans `ScaleService`. A count that doesn't fit is a title, one sentence, and the button that sets the count that does. What can't be scheduled says why in place of the controls.
- **CLI:** `dockwell services scale <id> --replicas 3 [--selector pool:web | --server-ids …]`, `dockwell services placement`, and `dockwell servers cordon|uncordon|drain --server-ids …`, generated from the API, and `dockwell servers reboot --drain`.

### Numbers

- **This area takes 420 to 429** in the resource specs and the public API: `Service.placement` 420, `ServerHost.cordoned` 420, `Server.cordoned` 420, `Server.drain_change_id` 421, `PlanRebootRequest.drain` 420, `InstanceHealth.volumes` 420 and `InstanceHealth.volumes_read` 421. New messages number from 1.
- **Agent protocol:** none. The block 540 to 549 is held for the scheduler's later slices. No migration.

## Alternatives considered

- **Several replicas of a service on one server:** it needs ADR 0027's local replicas, with their crash states and a port each, for little gain before fleet ingress. Spread across servers is the PRD's default.
- **A cordon as a reserved label, `dockwell.io/cordoned`:** no proto field, but a person editing labels could lift it, and the label sheet would have to hide it.
- **Pools as named records with a selector each:** another kind to keep in step with labels, where a label already names a group.
- **Rescheduling on its own when a server leaves:** a change nobody asked for. It belongs with F7, behind a plan.
- **Scoring by a weighted sum of free memory and CPU:** harder to explain in one reason. An order of plain keys reads as it decides.

## Consequences

- A service's count and pool are revisioned with it, on Activity and undoable.
- Scaling, cordoning and draining are plans with reasons, and reversible.
- F3 can take each healthy replica as an upstream. Until then a domain reaches one replica, through its route's server.
- F6 lifts the one-server rule for Git builds. F7 adds moving stateful services and rescheduling after a server is lost.
