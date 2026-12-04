-- SPDX-License-Identifier: AGPL-3.0-only
-- The same in 0072_fleet_changes.postgres.sql. A plan is JSON, as the engine writes it,
-- and revision.FleetOf says the same of a new one, in the same order. Each plan is
-- searched as it's stored, for keys only some plans have, without making text of
-- it; what each change is comes out once, materialized, and each change is written
-- once, with what comes first winning.

WITH classified AS MATERIALIZED (
  SELECT c.id, CASE
    WHEN instr(c.plan, CAST('"AgentUpgrade":{' AS BLOB)) > 0 THEN 'agent_upgrade'
    WHEN instr(c.plan, CAST('"Reboot":{' AS BLOB)) > 0 THEN 'reboot'
    WHEN instr(c.plan, CAST('"Install":{' AS BLOB)) > 0 THEN 'install_updates'
    WHEN instr(c.plan, CAST('"Unit":{' AS BLOB)) > 0 THEN 'system_service'
    WHEN instr(c.plan, CAST('"Removes":{' AS BLOB)) > 0 THEN 'remove_server'
    WHEN instr(c.plan, CAST('"FleetMove":{' AS BLOB)) > 0
      OR instr(c.plan, CAST('"LossMove":{' AS BLOB)) > 0
      OR instr(c.plan, CAST('"Drains":[' AS BLOB)) > 0
      OR instr(c.plan, CAST('"Reason":"loss_rebalance"' AS BLOB)) > 0 THEN 'move'
    WHEN instr(c.plan, CAST('"FleetIngress":"' AS BLOB)) > 0
      OR instr(c.plan, CAST('"Path":"fleet.sign_in_key_fingerprint","Op":1,' AS BLOB)) > 0
      OR instr(c.plan, CAST('"Path":"fleet.sign_in_key_fingerprint","Op":2,' AS BLOB)) > 0
      OR instr(c.plan, CAST('"Path":"fleet.address_slot","Op":1,' AS BLOB)) > 0
      OR instr(c.plan, CAST('"Path":"fleet.address_slot","Op":2,' AS BLOB)) > 0 THEN 'fleet_domain'
    WHEN EXISTS (SELECT 1 FROM change_items i WHERE i.change_id = c.id AND i.kind = 'fleet.mesh') THEN 'private_network'
  END AS fleet
  FROM changes c
)
UPDATE changes SET fleet = classified.fleet
FROM classified
WHERE changes.id = classified.id AND classified.fleet IS NOT NULL;

CREATE INDEX changes_fleet ON changes (fleet, created_at, id);
