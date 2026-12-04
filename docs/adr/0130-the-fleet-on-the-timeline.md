# 0130. The fleet on the timeline

- Status: Accepted
- Date: 2026-12-03

## Context

The fleet screens audit (#1049, group E) found two gaps for someone running several servers:

- **Activity had no view of the fleet.** Its kinds were Changes, Servers, Access, Health, Backups and Alerts. A private network path change sat among app installs under Changes.
- **A server going down was never recorded.** Servers listed only joins, renames and addresses, and Health showed nothing. There was no way to see when web-3 went down, or when it came back.
- **Fleet actions had no history.** The rail's *Fleet actions* opened only New fleet action. Its recent list paged through every change, 200 at a time, for those with waves, as ListChanges had no filter.

What exists:

- The timeline ([ADR 0020](0020-the-event-timeline.md)) is changes and audit events. Each event has one kind, and CountEvents counts each kind and a total.
- The fleet hub says how each server is: connected, unreachable once its agent's stream closes, or pending until its agent first connects. Servers calls an unreachable server down at once. An agent moving to a renewed certificate closes its stream and opens the next, and the hub holds it as connected for a few seconds between them.
- A fleet action is a change over a set ([ADR 0094](0094-fleet-actions.md)), whose plan says which host step it takes.

## Decision

### A server going down and coming back are server events, and what's down is a row

- **`server.down` and `server.back`** are audit events about the server, its subject and target, by Dockwell, automatic. Their detail says when its agent went quiet and when it came back, which the API gives as `Event.outage`.
- **What's down now is `server_outages`,** one row a server at most, with when it went quiet. The events are the history; the row is the state. A down event and its row are written in one transaction, and a back event with the row's removal, so the two never disagree.
- **Down after a minute away.** An agent restarting, its certificate renewed, or the control plane restarting is over within that. The minute counts from when the agent was last heard, or from when the control plane started, whichever is later, as every agent dials in again then.
- **Back after 30 seconds of an open stream.** The hub counts an agent's open streams apart from the one it holds for a move, and says when the first of those open now opened. Back waits until that's 30 seconds ago: a stream that drops, or a hold whose next stream never comes, starts the count again. Servers still reads a held stream as connected. An agent that flaps makes one pair, however often it flaps.
- **A server waiting for its agent is never down.** It records nothing until it connects.
- **The recovery rule.** At start, the recorder reads `server_outages` for the servers still in the fleet, and nothing else: never the audit log, and never an event's time, so a clock set back between down and back doesn't reopen an outage.
- **A removed server's outage ends with it.** Each write holds the server's row first (on Postgres, with `FOR UPDATE`; SQLite has one writer) and records nothing for a server removed since the hub said how it was. Revoking a server deletes its row in the same transaction.
- **A backup leaves the row out, and a move keeps it.** A backup restored later would read an outage that ended since as going on; after a restore, the recorder finds a server that's still down again. A move to another machine opens its copy at once, so it keeps the rows, and the control plane there ends those outages rather than recording each again. Both keep the audit history.
- **Who sees them is who sees a server's other events.** A server belongs to the install, so its events are for admins and the owner, as a join is.
- **They aren't managed state,** so no change records them, as with a health event.

### Each change says what it does to the fleet

- **`changes.fleet`** (migration 0072) says what a change does to the fleet as a whole:
  - a fleet action, by its host step: `install_updates`, `reboot`, `system_service` or `agent_upgrade`;
  - `remove_server`;
  - `move`, for replicas moved between servers, a drain, or a rebalance, which its plan notes as `loss_rebalance` ([ADR 0118](0118-a-small-scheduler-replicas-pools-cordon-and-drain.md));
  - `fleet_domain`, for a route whose fleet ingress is turned on or off ([ADR 0120](0120-fleet-ingress.md));
  - `private_network`, for the fleet mesh, measured path changes included.

  It's empty for any other change, an ordinary route or service edit included.
- **A route's fleet mode is read from the route.** A fleet route needs no field set, so its plan records `FleetIngress`, "on" or "off", from its spec before and after, as it's planned. A route deleted isn't served otherwise, so it's neither.
- **The engine sets the scope wherever it records a plan,** `Propose` and `commitOwned` alike, so a measured private network path change, which Dockwell makes on its own, has it too.
- **The migration fills it in for the changes before it,** searching each stored plan once, as bytes, for keys only some plans have, and writing each change once. A route's fleet mode before 0072 is known only where a field only a fleet route has, its sign-in key's fingerprint or its address slot, came or went. The control backup's position doesn't move for it, as it isn't an edit of managed state.

### Fleet is a view across the other kinds

- **`EVENT_KIND_FLEET`** keeps the changes with a fleet scope, and servers joining, being renamed or removed, going down and coming back, and fleet ingress events.
- **Each of its events keeps its own kind.** A server going down is a server event, and a reboot is a change. Fleet is how someone looks at them together, not a place they move to.
- **The timeline lists measured private network path changes** though Dockwell made them, with every change and under Fleet, and counts them so.
- **CountEvents counts Fleet on its own, and leaves it out of the total,** so the total still counts each event once.
- **A page of Fleet for someone below an admin says only what they may see.** Server events, fleet actions, removals and the private network are the install's, so their query leaves those out; what's left, a move or a domain's fleet ingress in a project and fleet ingress events about an app, is placed one by one, and the page reads on until it's full or the timeline ends. Its next token comes from what they may see, so neither the page nor the token says what they may not. A watch's first page is the same.
- **The panel matches Fleet on the control plane.** Only it knows a change's place in the fleet, so a Fleet view reads its page again as events come, as a server's filter does.

### Fleet actions lists what the fleet ran

- **ListChanges takes `fleet_actions`,** which keeps the four fleet actions, leaves out plans discarded unapplied before it pages, and gives someone below an admin none, as each server's host is the install's. With `started` it keeps those that started applying, as New fleet action's recent box asks.
- **Each row is the change in brief:** its waves by server name, or its servers with no waves, one resource with its host step, and `Change.fleet_action` with how many steps it has, how many are done, and which servers failed, instead of each step. Opening it reads the plan and steps in full with GetChange.
- **`/fleet-actions` lists the fleet actions,** newest first: what each did, on which servers and in how many waves, who started it and when, and its state, with how it ended where it failed. Each opens its plan and result. The newest page is read again every 5 seconds while one on it is under way, and every 30 otherwise; older pages are read once.
- **New fleet action is its primary button,** at `/fleet-actions?new=true`. Servers picked on Servers, or a selector, open the form at once, as before.

## Alternatives considered

- **Down as soon as the stream closes, as Servers says it:** every agent restart and control-plane restart would record an outage, and a flapping agent would flood Activity.
- **What's down read from the newest of each server's events:** a scan of the audit log at every start, and an order of events by their times, which a clock set back reverses.
- **Moving the fleet's events to a Fleet kind of their own:** Servers would lose joins and outages, and Changes would lose fleet actions, which are changes.
- **Telling a fleet change from its plan as it's read:** every read of the timeline would decode every plan, as #686 found costly, and no query could page by it.
- **A Fleet page for someone below an admin read to a budget:** hidden events could use the budget up and hide what they may see behind them, or a token past it would say there's more.

## Consequences

- An outage of under a minute isn't on the timeline. Servers still shows it while it lasts.
- A route's fleet ingress turned on or off before 0072, with neither a sign-in key nor an address slot, reads as no fleet change.
- A Fleet page for someone below an admin reads every candidate it must, which costs more where a project's fleet events are many and few are theirs.
