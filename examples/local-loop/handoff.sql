BEGIN;
REVOKE CREATE ON SCHEMA public FROM PUBLIC;
CREATE TABLE IF NOT EXISTS example_builds (
  run_id text PRIMARY KEY, spec_sha256 text NOT NULL, html text NOT NULL,
  browser_verified boolean NOT NULL DEFAULT false
);
CREATE TABLE IF NOT EXISTS example_model (
  run_id text PRIMARY KEY, state text NOT NULL, html text, github_repo text
);
ALTER TABLE example_builds ENABLE ROW LEVEL SECURITY;
ALTER TABLE example_model ENABLE ROW LEVEL SECURITY;
DO $$
BEGIN
  IF NOT EXISTS (SELECT FROM pg_policies WHERE tablename='example_builds' AND policyname='own_run') THEN
    CREATE POLICY own_run ON example_builds USING (current_user = 'loop_' || replace(run_id,'-',''));
  END IF;
  IF NOT EXISTS (SELECT FROM pg_policies WHERE tablename='example_model' AND policyname='own_run') THEN
    CREATE POLICY own_run ON example_model USING (current_user = 'loop_' || replace(run_id,'-',''));
  END IF;
END
$$;
COMMIT;
