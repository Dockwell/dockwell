-- SPDX-License-Identifier: AGPL-3.0-only
-- The same in 0072_fleet_changes.sqlite.sql. A plan is JSON, as the engine writes it,
-- and revision.FleetOf says the same of a new one, in the same order. Each plan is
-- searched as it's stored, for keys only some plans have, without making text of
-- it; what each change is comes out once, materialized, and each change is written
-- once, with what comes first winning.

-- Filling in what each change did is no edit of managed state, so it doesn't move the
-- control backup's position: that trigger, row by row, would rewrite its one row as
-- many times as there are changes.
ALTER TABLE changes DISABLE TRIGGER control_backup_changes;

WITH classified AS MATERIALIZED (
  SELECT c.id, CASE
    WHEN position(convert_to('"AgentUpgrade":{', 'UTF8') in c.plan) > 0 THEN 'agent_upgrade'
    WHEN position(convert_to('"Reboot":{', 'UTF8') in c.plan) > 0 THEN 'reboot'
    WHEN position(convert_to('"Install":{', 'UTF8') in c.plan) > 0 THEN 'install_updates'
    WHEN position(convert_to('"Unit":{', 'UTF8') in c.plan) > 0 THEN 'system_service'
    WHEN position(convert_to('"Removes":{', 'UTF8') in c.plan) > 0 THEN 'remove_server'
    WHEN position(convert_to('"FleetMove":{', 'UTF8') in c.plan) > 0
      OR position(convert_to('"LossMove":{', 'UTF8') in c.plan) > 0
      OR position(convert_to('"Drains":[', 'UTF8') in c.plan) > 0
      OR position(convert_to('"Reason":"loss_rebalance"', 'UTF8') in c.plan) > 0 THEN 'move'
    WHEN position(convert_to('"FleetIngress":"', 'UTF8') in c.plan) > 0
      OR position(convert_to('"Path":"fleet.sign_in_key_fingerprint","Op":1,', 'UTF8') in c.plan) > 0
      OR position(convert_to('"Path":"fleet.sign_in_key_fingerprint","Op":2,', 'UTF8') in c.plan) > 0
      OR position(convert_to('"Path":"fleet.address_slot","Op":1,', 'UTF8') in c.plan) > 0
      OR position(convert_to('"Path":"fleet.address_slot","Op":2,', 'UTF8') in c.plan) > 0 THEN 'fleet_domain'
    WHEN EXISTS (SELECT 1 FROM change_items i WHERE i.change_id = c.id AND i.kind = 'fleet.mesh') THEN 'private_network'
  END AS fleet
  FROM changes c
)
UPDATE changes SET fleet = classified.fleet
FROM classified
WHERE changes.id = classified.id AND classified.fleet IS NOT NULL;

ALTER TABLE changes ENABLE TRIGGER control_backup_changes;

CREATE INDEX changes_fleet ON changes (fleet, created_at, id);
