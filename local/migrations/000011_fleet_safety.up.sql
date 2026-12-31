BEGIN;
CREATE TABLE fleet_safety (
 singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
 epoch bigint NOT NULL DEFAULT 1 CHECK(epoch > 0),
 stopped boolean NOT NULL DEFAULT false,
 status text NOT NULL DEFAULT 'running' CHECK(status IN ('running','stopping','stopped_confirmed')),
 actor text NOT NULL DEFAULT '',
 reason text NOT NULL DEFAULT '',
 updated_at timestamptz NOT NULL DEFAULT now(),
 CHECK(stopped = (status <> 'running'))
);
INSERT INTO fleet_safety(singleton) VALUES(true);
ALTER TABLE jobs ADD COLUMN safety_epoch bigint NOT NULL DEFAULT 0;
CREATE TABLE capability_grants (
 id uuid PRIMARY KEY,
 token_sha256 text NOT NULL UNIQUE,
 job_id uuid NOT NULL REFERENCES jobs(id) ON DELETE RESTRICT,
 epoch bigint NOT NULL,
 profile text NOT NULL,
 scope jsonb NOT NULL,
 expires_at timestamptz NOT NULL,
 revoked_at timestamptz,
 created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE fleet_dispatch_intents (
 id uuid PRIMARY KEY,
 job_id uuid NOT NULL REFERENCES jobs(id) ON DELETE RESTRICT,
 epoch bigint NOT NULL,
 namespace text NOT NULL,
 name text NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now(),
 resolved_at timestamptz
);
CREATE UNIQUE INDEX fleet_dispatch_one_pending_job ON fleet_dispatch_intents(job_id) WHERE resolved_at IS NULL;
CREATE TABLE fleet_safety_events (
 id uuid PRIMARY KEY,
 epoch bigint NOT NULL,
 actor text NOT NULL,
 action text NOT NULL,
 payload jsonb NOT NULL,
 created_at timestamptz NOT NULL DEFAULT now()
);
COMMIT;
