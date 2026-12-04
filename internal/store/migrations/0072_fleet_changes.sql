-- SPDX-License-Identifier: AGPL-3.0-only

-- What a change does to the fleet, for Activity's Fleet kind and the list of fleet
-- actions: install_updates, reboot, system_service or agent_upgrade for a fleet
-- action (ADR 0094), remove_server, move for replicas moved between servers,
-- fleet_domain for a domain's fleet ingress turned on or off, or private_network.
-- Empty for any other change. The dialect files fill it in for the changes before
-- it, from their plans, in one pass, then index it (ADR 0130).
ALTER TABLE changes ADD COLUMN fleet TEXT NOT NULL DEFAULT '';

-- The servers recorded as down, with when each went quiet: the current state of
-- server.down and server.back, which those events say as history. A row comes with
-- a down event and goes with its back event, in the same transaction, so what's
-- down never depends on the events' times (ADR 0130).
CREATE TABLE server_outages (
  server_id TEXT PRIMARY KEY,
  down_at   INTEGER NOT NULL
);
