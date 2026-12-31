BEGIN;
CREATE TABLE fleet_pod_terminations (
 pod_uid text PRIMARY KEY CHECK(pod_uid <> ''),
 epoch bigint NOT NULL,
 namespace text NOT NULL,
 name text NOT NULL,
 node_name text NOT NULL,
 observed_at timestamptz NOT NULL DEFAULT now(),
 resolved_at timestamptz,
 resolved_by text,
 evidence text,
 CHECK ((resolved_at IS NULL) = (resolved_by IS NULL)),
 CHECK ((resolved_at IS NULL) = (evidence IS NULL))
);
CREATE INDEX fleet_pod_terminations_pending ON fleet_pod_terminations(epoch) WHERE resolved_at IS NULL;
COMMIT;
