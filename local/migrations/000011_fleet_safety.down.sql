BEGIN;
DROP TABLE fleet_safety_events;
DROP TABLE capability_grants;
DROP TABLE fleet_dispatch_intents;
ALTER TABLE jobs DROP COLUMN safety_epoch;
DROP TABLE fleet_safety;
COMMIT;
