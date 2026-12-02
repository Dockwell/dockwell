# 0128. Renaming a server

- Status: Accepted
- Date: 2026-12-01

## Context

A server keeps the name it joined with: its hostname's first label, lowercase, made unique with `-2`, `-3` and on (`identity.ServerName`). An owner who moved their control plane to a second machine with the same hostname got `<name>-2`, and had no way to change it, in the panel, the CLI or the API.

A server is known by its ID almost everywhere. Before a rename can be offered, each place that holds a server's name rather than reading it from the `servers` table has to be found, as a rename would leave it wrong:

- **Specs.** `BuildServer.server` (a project's and a service's build server, [ADR 0122](0122-fleet-builders-and-image-distribution.md)) takes a server "by name or ID", and the panel saved the name. After a rename, nothing would match it, and the next build would fail with "no server matches the build server setting". It is the only spec field that names a server by name: placements are label selectors ([ADR 0091](0091-server-labels.md)), replicas, mesh members and links, and host specs use IDs. Rewriting the stored name at a rename isn't enough on its own: an Undo of that rewrite, or a roll-back to a revision from before it, puts the name back, and once another server has it, builds go there without a word.
- **The agent.** It keeps the name it joined with in `agent.json`, and the control plane sends the current one in `Welcome` on each connection. The agent logs it and `dockwell join` quotes it when the server already joined; nothing acts on it.
- **Agent sessions.** The control plane keeps the name in each agent stream's session for the words of its errors ("web-1's agent can't …").
- **History.** Plans of past changes, alerts already opened (their title and detail are the words sent), deliveries and Activity entries quote the name as it was. Activity's subject, an alert's `server_name`, a backup's and every other API answer read the name by ID when asked.
- **References by name at a call.** The CLI's `--on`, `--server` and the changes API's server names resolve to IDs when called, so a script that names a server by its old name fails with the names there are, as it would for any name that isn't one.
- `FleetMeshRetired.server_name` names a removed server, which can't be renamed.

## Decision

`ServerService.RenameServer` gives a server another name: `dockwell servers rename <server> --name <new>`, and Rename in a server's row menu on Servers and in its page's header menu.

- **The rules are join's.** Lowercase letters, digits and hyphens, 1 to 63 characters, starting and ending with a letter or a digit, no two hyphens in a row: exactly what `ServerName` can make, so a renamed server reads as one that joined (`identity.CheckServerName`). What's given is trimmed and made lowercase first, so a name is unique whatever its case. It is unique among the servers in the fleet, as the store's index on active names already holds; a removed server's name is free.
- **It's the server's identity record, not a spec.** Like its public address ([ADR 0034](0034-a-servers-public-address.md)) and its revocation, the name lives in the `servers` table, which no revision holds, so a rename is no plan: it's on Activity as `server.rename` with the name it replaced (`EventSetting{setting: "server.name", value, previous}`), and every watch of the fleet hears of it at once, as WatchServers sends the server again.
- **A build server is always kept by its ID.** Every change goes through the revision engine's proposal, so that's where a name becomes an ID (`nameBuilders`), whoever writes it: the panel, the CLI, the API, an older client, an import, an Undo and a roll-back. A name is the server that has it now. What an Undo or a roll-back puts back is a spec from earlier, so a name in it is the server that had that name when the spec was current, read from the `server.rename` events: a server renamed since, or another one since given the old name, doesn't change what it meant. A name no server had then is refused, with the names there are, unless the setting held it already, so a change of something else in the project still goes through. Naming the same builder by its ID isn't a change of how the app builds, so nothing builds again for it.
- **Settings saved before this are rewritten as the server is renamed.** A project or a service saved by name before the engine kept IDs still holds it, so a rename names each that holds the old name by its ID first, in a change of the renaming person's (`revision.Engine.KeepServerNamed`, "Build settings name web-a by its ID, for its rename to builder-1"), made only when one does. The change takes no step on any server: a build server is read only by the control plane. If its plan had any step, it's discarded and the rename refused. Undoing that change puts back the name, which becomes the same ID on the way in. Renames take turns on one control plane; with several control-plane processes on one PostgreSQL they may not, and nothing depends on it: a name is resolved as it's saved, and the store's unique index on active names orders the renames.
- **What's left by name is converted as the control plane starts.** `KeepBuildServersByID` names by its ID each build server a project or an app still names by a name, as the server that had the name when the setting was saved, in one change of Dockwell's own that takes no step. A name that meant a server removed since is kept as that server's ID, so no server that joins with the name, or is renamed to it, takes its builds. A name that meant no server is left as it is, and its project or app gets a built-in "Build server gone" alert until a change names another; the next save of that name is refused. A builder is matched by its ID alone, so a name in a setting never matches a server.
- **A removed server is refused as a build server** as it's saved, an Undo's or a roll-back's too, unless the setting held that server already, so a change of something else still goes through: "web-c left the fleet, so shop can't build there. Choose another build server: …".
- **The server is named by its ID or its name.** The API and `dockwell servers rename <server> --name <new>` take either, resolved as `--on` resolves a name.
- **The control plane's own copies follow.** The fleet hub's server and each connected agent's session take the new name, so errors and new alerts say it at once.
- **History stays as it was.** An alert opened before the rename keeps its title and detail, as its resolved message quotes the firing one; Activity entries keep the words they had, and `server.rename` says both names. The agent's `agent.json` keeps the name it joined with; the control plane tells it the current one on its next connection, and it logs that.

## Consequences

- An owner can name servers as they think of them, and a second machine with the same hostname is one click from a name of its own.
- A script that names a server by its old name fails at its next call, with the names there are. Scripts that use IDs are untouched.
- A script, the generated CLI's `--set build_server.server=<name>` or an older panel can still name a build server by name; it's kept as the ID, and a name no server has is refused.
- The panel's build server picker saves the ID, and says "Removed server srv_01…" for one that left the fleet.
- `dockwell join` on a joined server quotes the name it joined with, beside its ID, until it's joined again.
