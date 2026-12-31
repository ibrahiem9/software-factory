BEGIN;
CREATE TABLE factory_plans (
 run_id uuid PRIMARY KEY REFERENCES factory_intakes(id) ON DELETE RESTRICT,
 revision uuid NOT NULL DEFAULT gen_random_uuid(),
 digest text NOT NULL,
 document jsonb NOT NULL,
 approved_digest text,
 approved_by text,
 approved_at timestamptz,
 CHECK (approved_digest IS NULL OR approved_digest=digest)
);
CREATE TABLE factory_plan_issues (
 run_id uuid NOT NULL REFERENCES factory_plans(run_id) ON DELETE RESTRICT,
 stable_id text NOT NULL,
 issue_number integer,
 publication_started boolean NOT NULL DEFAULT false,
 task_id uuid UNIQUE REFERENCES tasks(id) ON DELETE RESTRICT,
 estimate_cents bigint NOT NULL CHECK (estimate_cents > 0),
 depth integer NOT NULL CHECK (depth >= 0),
 state text NOT NULL DEFAULT 'waiting' CHECK (state IN ('waiting','scheduled','merged_verified','blocked')),
 evidence text NOT NULL DEFAULT '',
 scheduled_at timestamptz,
 PRIMARY KEY(run_id,stable_id),
 UNIQUE(run_id,issue_number)
);
CREATE TABLE factory_plan_edges (
 run_id uuid NOT NULL,
 issue_id text NOT NULL,
 prerequisite_id text NOT NULL,
 PRIMARY KEY(run_id,issue_id,prerequisite_id),
 FOREIGN KEY(run_id,issue_id) REFERENCES factory_plan_issues(run_id,stable_id) ON DELETE RESTRICT,
 FOREIGN KEY(run_id,prerequisite_id) REFERENCES factory_plan_issues(run_id,stable_id) ON DELETE RESTRICT,
 CHECK(issue_id <> prerequisite_id)
);
COMMIT;
